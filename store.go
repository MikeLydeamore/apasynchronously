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
	GameApps   map[string]string       `json:"gameApps"` // game -> program, shortcut or URL, for games without a patch. "" means its client is all it needs.
	// GameClients: game -> Archipelago client opened with its program. "" means the user wants none.
	GameClients map[string]string `json:"gameClients"`
}

// knownClients are games that need a client from the Archipelago Launcher running beside them,
// or for clientOnly games, on its own.
var knownClients = map[string]string{
	"Kingdom Hearts":   "KH1 Client",
	"Kingdom Hearts 2": "KH2 Client",
	"Starcraft 2":      "Starcraft 2 Client",
}

var clientOnly = []string{"Starcraft 2"}

// linkClients accept an archipelago:// link when they start, so they can connect by themselves.
// Others fail to start if they are given one.
var linkClients = map[string]bool{"Starcraft 2 Client": true}

type Async struct {
	Name     string `json:"name"`
	Notes    string `json:"notes"`
	Archived bool   `json:"archived"`
	// Password is the room's, which every slot in it shares. Few rooms have one.
	Password string `json:"password,omitempty"`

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
	// Mods are the extra ones a Factorio slot is played with. nil means the user hasn't been asked.
	Mods *[]string `json:"mods,omitempty"`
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
	if d.Settings.GameClients == nil {
		d.Settings.GameClients = map[string]string{}
	}
	for game, client := range knownClients {
		if _, set := d.Settings.GameClients[game]; !set {
			d.Settings.GameClients[game] = client
		}
	}
	for _, game := range clientOnly {
		if _, set := d.Settings.GameApps[game]; !set {
			d.Settings.GameApps[game] = ""
		}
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
