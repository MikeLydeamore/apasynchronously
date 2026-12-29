package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

type Settings struct {
	Theme      string                  `json:"theme,omitempty"` // "light", "dark", or empty to follow Windows
	PopTracker string                  `json:"popTracker"`
	Trackers   map[string]*GameTracker `json:"trackers"` // game -> tracker
	Discord    string                  `json:"discord"`
	OutputDir  string                  `json:"outputDir"`
	Launcher   string                  `json:"launcher"`
	GameApps   map[string]string       `json:"gameApps"` // game -> program, shortcut or URL, for games without a patch
}

type Async struct {
	Name     string `json:"name"`
	Notes    string `json:"notes"`
	Archived bool   `json:"archived"`

	// Filled in from CheeseTracker.
	Tracker string `json:"tracker,omitempty"`
	// SameAs: the user confirmed that this seed is the multiworld of another async.
	SameAs string `json:"sameAs,omitempty"`
	Room   string `json:"room,omitempty"`
	Server string `json:"server,omitempty"`
}

type SlotMeta struct {
	Async string `json:"async,omitempty"` // set when the user moved the slot
	Notes string `json:"notes,omitempty"`
	Done  bool   `json:"done,omitempty"`
}

type ManualSlot struct {
	Async string `json:"async"`
	Name  string `json:"name"`
	Game  string `json:"game"`
}

type Data struct {
	Settings Settings                 `json:"settings"`
	Asyncs   map[string]*Async        `json:"asyncs"`
	Slots    map[string]*SlotMeta     `json:"slots"`
	Manual   map[string]*ManualSlot   `json:"manual"`
	Imported map[string]*ImportedSlot `json:"imported"`
	Update   UpdateCheck              `json:"update"`
}

func loadData(path string) (*Data, error) {
	d := &Data{}
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, d)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return nil, err // never start empty over a file we failed to read
	}
	if d.Settings.GameApps == nil {
		d.Settings.GameApps = map[string]string{}
	}
	if d.Settings.Trackers == nil {
		d.Settings.Trackers = map[string]*GameTracker{}
	}
	if d.Asyncs == nil {
		d.Asyncs = map[string]*Async{}
	}
	if d.Slots == nil {
		d.Slots = map[string]*SlotMeta{}
	}
	if d.Manual == nil {
		d.Manual = map[string]*ManualSlot{}
	}
	if d.Imported == nil {
		d.Imported = map[string]*ImportedSlot{}
	}
	return d, nil
}

func (d *Data) save(path string) error {
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
