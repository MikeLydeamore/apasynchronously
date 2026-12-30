package main

import (
	"archive/zip"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Patch is one player's file found in the output folder.
type Patch struct {
	Key        string // identifies the slot: multiworld + player number, or the path if neither is known
	Multiworld string // room ID (website download) or seed (local generation); "" when unknown
	Player     int
	Name       string
	Game       string
	Server     string
	Path       string
	Modified   time.Time
	OldKey     string // the key that earlier versions gave this file, if it was a different one
}

var (
	// Website download: P3_InsaneCrystal_<22 character room ID>
	reRoom = regexp.MustCompile(`^P(\d+)_(.*)_([A-Za-z0-9_-]{22})$`)
	// Generated locally: AP_<seed>_P3_InsaneCrystal
	reSeed = regexp.MustCompile(`^AP[_+]([A-Za-z]*\d+)_P(\d+)_(.*)$`)
	// Website slot file: AP_<room ID>_P3_InsaneCrystal, or AP_<room ID>_SP
	reSlotFile = regexp.MustCompile(`^AP[_+]([A-Za-z0-9_-]{22})_(?:P(\d+)_(.*)|SP)$`)
	// Factorio mod: AP-<seed>-P3-InsaneFactorio_0.6.6
	reFactorio = regexp.MustCompile(`^AP-(.+?)-P(\d+)-(.*)_\d+\.\d+\.\d+$`)
	// "file (1).apx" from downloading twice
	reCopy = regexp.MustCompile(`\s*\(\d+\)$`)
)

func parseName(file string) (mw string, player int, name string) {
	stem := reCopy.ReplaceAllString(strings.TrimSuffix(file, filepath.Ext(file)), "")
	if m := reSeed.FindStringSubmatch(stem); m != nil {
		player, _ = strconv.Atoi(m[2])
		return m[1], player, m[3]
	}
	if m := reSlotFile.FindStringSubmatch(stem); m != nil {
		player, _ = strconv.Atoi(m[2])
		return m[1], player, m[3]
	}
	if m := reFactorio.FindStringSubmatch(stem); m != nil {
		player, _ = strconv.Atoi(m[2])
		return m[1], player, m[3]
	}
	if m := reRoom.FindStringSubmatch(stem); m != nil {
		player, _ = strconv.Atoi(m[1])
		return m[3], player, m[2]
	}
	return "", 0, stem
}

type manifest struct {
	Game   string  `json:"game"`
	Player *int    `json:"player"`
	Name   string  `json:"player_name"`
	Server *string `json:"server"`
}

func readManifest(path string) *manifest {
	z, err := zip.OpenReader(path)
	if err != nil {
		return nil
	}
	defer z.Close()
	for _, f := range z.File {
		if !strings.HasSuffix(f.Name, "archipelago.json") {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil
		}
		defer r.Close()
		var m manifest
		if json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&m) != nil {
			return nil
		}
		return &m
	}
	return nil
}

// isPatchExt reports whether the Archipelago Launcher opens files of this type as a slot's patch.
func isPatchExt(ext string) bool {
	return strings.HasPrefix(ext, ".ap") && ext != ".apworld" && ext != ".apsave"
}

func readPatch(root, path string, mod time.Time) *Patch {
	ext := strings.ToLower(filepath.Ext(path))
	if !isPatchExt(ext) && ext != ".zip" {
		return nil
	}
	m := readManifest(path)
	if ext == ".zip" && (m == nil || m.Player == nil) {
		return nil // a whole generated multiworld, or an unrelated zip
	}
	p := &Patch{Path: path, Modified: mod}
	p.Multiworld, p.Player, p.Name = parseName(filepath.Base(path))
	if m != nil {
		p.Game = m.Game
		if m.Player != nil {
			p.Player = *m.Player
		}
		if m.Name != "" {
			p.Name = m.Name
		}
		if m.Server != nil {
			p.Server = *m.Server
		}
	}
	if _, ok := factorioWorlds[p.Game]; ok && ext == ".zip" {
		if m := readFactorioMod(path); m != nil {
			p.Game = m.game(p.Game)
		}
	}
	if p.Game == "" {
		p.Game = "Unknown (" + ext + ")"
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		rel = path
	}
	p.Key = "file:" + filepath.ToSlash(rel)
	if p.Multiworld != "" && p.Player > 0 {
		p.OldKey, p.Key = p.Key, p.Multiworld+"/P"+strconv.Itoa(p.Player)
	}
	return p
}

// launchable is false for zips: the Launcher would try to host them as a multiworld.
func (p *Patch) launchable() bool { return isPatchExt(strings.ToLower(filepath.Ext(p.Path))) }

// scan returns the newest patch for each slot under dir.
func scan(dir string) (map[string]*Patch, error) {
	if _, err := os.ReadDir(dir); err != nil {
		return nil, err
	}
	found := map[string]*Patch{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // skip what can't be read, keep going
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if p := readPatch(dir, path, info.ModTime()); p != nil {
			if old := found[p.Key]; old == nil || p.Modified.After(old.Modified) {
				found[p.Key] = p
			}
		}
		return nil
	})
	return found, err
}
