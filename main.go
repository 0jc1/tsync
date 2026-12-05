package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getlantern/systray"
)

const defaultRefreshInterval = 5 // seconds

type FileGroup struct {
	Source string   `json:"source_file_path"`
	Policy string   `json:"policy"` // newest_wins, source_wins
	Files  []string `json:"file_paths"`
}

type Config struct {
	RefreshInterval int64       `json:"refresh_interval"`
	FileGroups      []FileGroup `json:"file_groups"`
}

var (
	configPath string
	paused     atomic.Bool
)

// resolveConfigPath returns an absolute config path: the first CLI argument
// if given, else ~/Library/Application Support/tsync/config.json if it
// exists, else config.json in the current directory.
func resolveConfigPath() (string, error) {
	if len(os.Args) > 1 {
		return filepath.Abs(os.Args[1])
	}
	if dir, err := os.UserConfigDir(); err == nil {
		p := filepath.Join(dir, "tsync", "config.json")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return filepath.Abs("config.json")
}

// Load reads the config and makes every relative file path relative to the
// config file's directory, so behavior doesn't depend on the working directory.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var cfg Config
	if err := json.NewDecoder(f).Decode(&cfg); err != nil {
		return nil, err
	}

	base := filepath.Dir(path)
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(base, p)
	}
	for i := range cfg.FileGroups {
		g := &cfg.FileGroups[i]
		g.Source = abs(g.Source)
		for j := range g.Files {
			g.Files[j] = abs(g.Files[j])
		}
	}
	return &cfg, nil
}

type fileState struct {
	path string
	info os.FileInfo
	hash [sha256.Size]byte
}

func stat(path string) (*fileState, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	st := &fileState{path: path, info: info}
	copy(st.hash[:], h.Sum(nil))
	return st, nil
}

// overwrite atomically replaces dst with the contents of src: it writes a
// temp file in dst's directory, then renames it over dst. dst keeps its
// permissions and gets src's modification time.
func overwrite(dst string, src *fileState) (err error) {
	in, err := os.Open(src.path)
	if err != nil {
		return err
	}
	defer in.Close()

	mode := os.FileMode(0644)
	if info, err := os.Stat(dst); err == nil {
		mode = info.Mode().Perm()
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tsync-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()

	if _, err = io.Copy(tmp, in); err != nil {
		return err
	}
	if err = tmp.Chmod(mode); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	// Give the copy the source's mod time so it doesn't look "newer" than
	// the file it came from on the next pass.
	mt := src.info.ModTime()
	if err = os.Chtimes(tmp.Name(), mt, mt); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// copyIfDifferent overwrites each target whose content differs from src.
func copyIfDifferent(src *fileState, targets []string) {
	for _, path := range targets {
		if path == src.path {
			continue
		}
		dst, err := stat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("skip %s: %v", path, err)
			continue
		}
		if dst != nil && bytes.Equal(dst.hash[:], src.hash[:]) {
			continue
		}
		if err := overwrite(path, src); err != nil {
			log.Printf("copy %s -> %s failed: %v", src.path, path, err)
			continue
		}
		log.Printf("copied %s -> %s", src.path, path)
	}
}

func dedupe(paths []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, p := range paths {
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func Sync(fg FileGroup) {
	files := dedupe(fg.Files)

	switch fg.Policy {
	case "source_wins":
		if fg.Source == "" {
			log.Println("source_wins group has no source_file_path")
			return
		}
		src, err := stat(filepath.Clean(fg.Source))
		if err != nil {
			log.Printf("cannot sync group without source: %v", err)
			return
		}
		copyIfDifferent(src, files)

	case "newest_wins":
		var newest *fileState
		for _, path := range files {
			st, err := stat(path)
			if err != nil {
				log.Printf("skip %s: %v", path, err)
				continue
			}
			// Never let an empty file win: it's usually a save in progress
			// or an accident, and propagating it would wipe every copy.
			if st.info.Size() == 0 {
				continue
			}
			if newest == nil || st.info.ModTime().After(newest.info.ModTime()) {
				newest = st
			}
		}
		if newest == nil {
			log.Println("newest_wins group has no readable, non-empty file")
			return
		}
		copyIfDifferent(newest, files)

	default:
		log.Printf("unknown policy %q (want newest_wins or source_wins)", fg.Policy)
	}
}

func syncLoop() {
	var wg sync.WaitGroup
	for {
		interval := time.Duration(defaultRefreshInterval) * time.Second

		config, err := Load(configPath)
		if err != nil {
			log.Println("failed to load config:", err)
		} else {
			if config.RefreshInterval > 0 {
				interval = time.Duration(config.RefreshInterval) * time.Second
			} else {
				log.Printf("refresh_interval must be > 0, using %ds", defaultRefreshInterval)
			}

			if !paused.Load() {
				for _, group := range config.FileGroups {
					if len(group.Files) == 0 {
						log.Println("invalid group: no file_paths")
						continue
					}
					wg.Add(1)
					go func(g FileGroup) {
						defer wg.Done()
						Sync(g)
					}(group)
				}
				wg.Wait()
			}
		}

		time.Sleep(interval)
	}
}

func main() {
	var err error
	configPath, err = resolveConfigPath()
	if err != nil {
		log.Fatal(err)
	}
	log.Println("using config", configPath)

	// systray.Run blocks until quit, so all work starts from onReady.
	systray.Run(onReady, onExit)
}

func onReady() {
	systray.SetTitle("tsync")
	systray.SetTooltip("tsync")
	mOpenConfig := systray.AddMenuItem("Open Configuration", "Open")
	mPause := systray.AddMenuItem("Pause", "Toggle Pause")
	mQuit := systray.AddMenuItem("Quit", "Quit the whole app")

	go syncLoop()

	go func() {
		for {
			select {
			case <-mQuit.ClickedCh:
				log.Println("quit requested")
				systray.Quit()
				return

			case <-mPause.ClickedCh:
				if mPause.Checked() {
					mPause.Uncheck()
					paused.Store(false)
					log.Println("sync resumed")
				} else {
					mPause.Check()
					paused.Store(true)
					log.Println("sync paused")
				}

			case <-mOpenConfig.ClickedCh:
				if err := openInDefaultEditor(configPath); err != nil {
					log.Println("open config:", err)
				}
			}
		}
	}()
}

func onExit() {}

func openInDefaultEditor(path string) error {
	// No -W: waiting for the editor to quit would block the menu.
	return exec.Command("open", "-t", path).Run()
}
