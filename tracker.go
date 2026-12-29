package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GameTracker is how the user wants to track a game.
type GameTracker struct {
	Pack    string `json:"pack"` // PopTracker package_uid
	Variant string `json:"variant"`
	Target  string `json:"target"` // a different program or page, instead of a pack
}

// PackOption is one PopTracker pack variant the user can choose.
type PackOption struct {
	Pack    string `json:"pack"`
	Variant string `json:"variant"`
	Label   string `json:"label"`
	Game    string `json:"game"`
}

type packManifest struct {
	UID      string `json:"package_uid"`
	Name     string `json:"name"`
	Game     string `json:"game_name"`
	Variants map[string]struct {
		Name  string   `json:"display_name"`
		Flags []string `json:"flags"`
	} `json:"variants"`
}

// stripJSONC removes the comments and trailing commas PopTracker allows in manifests.
func stripJSONC(b []byte) []byte {
	b = []byte(strings.TrimPrefix(string(b), "\ufeff"))
	var out []byte
	for i := 0; i < len(b); i++ {
		switch {
		case b[i] == '"':
			start := i
			for i++; i < len(b) && b[i] != '"'; i++ {
				if b[i] == '\\' {
					i++
				}
			}
			out = append(out, b[start:min(i+1, len(b))]...)
		case b[i] == '/' && i+1 < len(b) && b[i+1] == '/':
			for i < len(b) && b[i] != '\n' {
				i++
			}
		case b[i] == '/' && i+1 < len(b) && b[i+1] == '*':
			for i += 2; i < len(b) && !(b[i] == '/' && b[i-1] == '*'); i++ {
			}
		case b[i] == '}' || b[i] == ']':
			t := strings.TrimRight(string(out), " \t\r\n")
			out = append([]byte(strings.TrimSuffix(t, ",")), b[i])
		default:
			out = append(out, b[i])
		}
	}
	return out
}

func readPack(p string) *packManifest {
	var r io.ReadCloser
	if st, err := os.Stat(p); err != nil {
		return nil
	} else if st.IsDir() {
		if r, err = os.Open(filepath.Join(p, "manifest.json")); err != nil {
			return nil
		}
	} else {
		z, err := zip.OpenReader(p)
		if err != nil {
			return nil
		}
		defer z.Close()
		for _, f := range z.File {
			// In the root, or in the single folder that wraps the pack.
			if path.Base(f.Name) == "manifest.json" && strings.Count(f.Name, "/") <= 1 {
				if r, err = f.Open(); err != nil {
					return nil
				}
				break
			}
		}
		if r == nil {
			return nil
		}
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, 1<<20))
	var m packManifest
	if err != nil || json.Unmarshal(stripJSONC(b), &m) != nil || m.UID == "" {
		return nil
	}
	return &m
}

// packDirs lists the folders PopTracker itself searches.
func packDirs(popTracker string) []string {
	home, _ := os.UserHomeDir()
	dirs := []string{filepath.Join(home, "PopTracker", "packs"), filepath.Join(home, "Documents", "PopTracker", "packs")}
	if d := os.Getenv("OneDrive"); d != "" {
		dirs = append(dirs, filepath.Join(d, "Documents", "PopTracker", "packs"))
	}
	if popTracker != "" {
		dirs = append(dirs, filepath.Join(filepath.Dir(popTracker), "packs"))
	}
	return dirs
}

func listPacks(dirs []string) []PackOption {
	seen, out := map[PackOption]bool{}, []PackOption{}
	for _, dir := range dirs {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			m := readPack(filepath.Join(dir, e.Name()))
			if m == nil {
				continue
			}
			name := m.Name
			if name == "" {
				name = m.UID
			}
			var ap, all []PackOption
			for id, v := range m.Variants {
				o := PackOption{Pack: m.UID, Variant: id, Label: name, Game: m.Game + " " + name}
				if v.Name != "" {
					o.Label += ": " + v.Name
				}
				all = append(all, o)
				for _, f := range v.Flags {
					if f == "ap" {
						ap = append(ap, o)
						break
					}
				}
			}
			if len(ap) == 0 { // nothing here can connect to Archipelago by itself
				if ap = all; len(ap) == 0 {
					ap = []PackOption{{Pack: m.UID, Label: name, Game: m.Game + " " + name}}
				}
				for i := range ap {
					ap[i].Label += " (no auto-tracking)"
				}
			}
			for _, o := range ap {
				if !seen[o] {
					seen[o] = true
					out = append(out, o)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

var reWord = regexp.MustCompile(`[\p{L}\p{N}]+`)

// packsFor puts the packs most likely to be for game first. likely says how many of them share a word with it.
func packsFor(game string, packs []PackOption) (sorted []PackOption, likely int) {
	words := func(s string) map[string]bool {
		out := map[string]bool{}
		for _, w := range reWord.FindAllString(strings.ToLower(strings.ReplaceAll(s, "é", "e")), -1) {
			switch w {
			case "the", "of", "and", "a", "pokemon", "archipelago", "ap", "tracker", "pack", "randomizer", "poptracker":
			default:
				out[w] = true
			}
		}
		return out
	}
	want := words(game)
	score := func(o PackOption) (n int) {
		for w := range words(o.Game) {
			if want[w] {
				n++
			}
		}
		return n
	}
	sorted = append([]PackOption{}, packs...)
	sort.SliceStable(sorted, func(i, j int) bool { return score(sorted[i]) > score(sorted[j]) })
	for _, o := range sorted {
		if score(o) > 0 {
			likely++
		}
	}
	return sorted, likely
}

func findPopTracker() string {
	home, _ := os.UserHomeDir()
	for _, pattern := range []string{
		filepath.Join(os.Getenv("ProgramFiles"), "PopTracker"),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "PopTracker"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "PopTracker"),
		filepath.Join(os.Getenv("ProgramData"), "PopTracker"),
		filepath.Join(home, "*op*racker*"),
		filepath.Join(home, "*", "*op*racker*"),
	} {
		for _, sub := range []string{"", "*op*racker*"} {
			found, _ := filepath.Glob(filepath.Join(pattern, sub, "poptracker.exe"))
			if len(found) > 0 {
				return found[len(found)-1]
			}
		}
	}
	return ""
}

// needSetup and needServer tell the window what to ask before a tracker can open.
type needSetup struct{ game string }

func (e needSetup) Error() string { return "Choose a tracker for " + e.game + " first." }

type needServer struct{ async string }

func (e needServer) Error() string { return "Enter the server address for this async first." }

// slotInfo is what is needed to open a slot, copied so it can be used without the lock.
type slotInfo struct {
	name   string
	player int
	game   string
	file   string // patch file, "" if there is none yet
	async  string
	room   string // room page, when known
	server string // last known address
}

func (a *App) find(key string) (*slotInfo, error) {
	p, i, m := a.patches[key], a.data.Imported[key], a.data.Manual[key]
	s := &slotInfo{}
	if m != nil {
		s.async, s.name, s.game = m.Async, m.Name, m.Game
	}
	if p != nil {
		s.name, s.player, s.server, s.game, s.file = p.Name, p.Player, p.Server, p.Game, p.Path
		if p.Multiworld != "" {
			s.async = "mw:" + p.Multiworld
			host, _, err := net.SplitHostPort(p.Server)
			if err == nil && reShortID.MatchString(p.Multiworld) {
				s.room = "https://" + host + "/room/" + p.Multiworld
			}
		}
	}
	if i != nil {
		s.async, s.player, s.game = i.Async, i.Player, i.Game
		if p == nil {
			s.name = i.Name
		}
	} else if meta := a.data.Slots[key]; meta != nil && meta.Async != "" {
		s.async = meta.Async
	}
	if s.game == "" {
		return s, errors.New("That slot is no longer here. Refresh and try again.")
	}
	if as := a.data.Asyncs[s.async]; as != nil {
		if as.Room != "" {
			s.room = as.Room
		}
		if as.Server != "" {
			s.server = as.Server
		}
	}
	return s, nil
}

// liveRoom returns a room's current address and slot names, waking the room if it has gone to sleep.
func (a *App) liveRoom(room string) (addr string, names []string, err error) {
	u, err := url.Parse(room)
	if err != nil || u.Scheme != "https" || !reShortID.MatchString(path.Base(u.Path)) {
		return "", nil, errors.New("unknown room address")
	}
	api := u.ResolveReference(&url.URL{Path: "/api/room_status/" + path.Base(u.Path)}).String()
	asleep := false
	status := func() error {
		var s struct {
			Port     int        `json:"last_port"`
			Activity string     `json:"last_activity"`
			Timeout  int        `json:"timeout"`
			Players  [][]string `json:"players"`
		}
		if err := a.getJSON(api, &s); err != nil {
			return err
		}
		addr, names = "", nil
		if s.Port > 0 {
			addr = net.JoinHostPort(u.Hostname(), strconv.Itoa(s.Port))
		}
		for _, p := range s.Players {
			names = append(names, append(p, "")[0])
		}
		last, terr := http.ParseTime(s.Activity)
		asleep = terr == nil && time.Since(last) > time.Duration(s.Timeout)*time.Second
		return nil
	}
	if err := status(); err != nil || (addr != "" && !asleep) {
		return addr, names, err
	}
	// Opening the room page is what starts a sleeping room.
	r, err := a.http.Get(u.String())
	if err != nil {
		return addr, names, err
	}
	r.Body.Close()
	for try := 0; try < 8; try++ {
		time.Sleep(a.wait)
		if err = status(); err != nil || addr == "" {
			continue
		}
		if c, derr := net.DialTimeout("tcp", addr, 2*time.Second); derr == nil {
			c.Close()
			break
		}
	}
	return addr, names, err
}

// refresh updates s, and the async's saved address, from its room.
func (a *App) refresh(s *slotInfo) error {
	if s.room == "" {
		return nil
	}
	addr, names, err := a.liveRoom(s.room)
	if err != nil {
		return err
	}
	// CheeseTracker shows a slot's alias if it has one, but connecting needs the real name.
	if s.player > 0 && s.player <= len(names) && names[s.player-1] != "" {
		s.name = names[s.player-1]
	}
	if addr == "" {
		return errors.New("the room has no address right now")
	}
	s.server = addr
	a.mu.Lock()
	defer a.mu.Unlock()
	if as := a.data.Asyncs[s.async]; as != nil && as.Room == s.room && as.Server != addr {
		as.Server = addr
		return a.data.save(a.dataPath)
	}
	return nil
}

// launchTracker opens a slot's tracker. It takes the lock itself, as waking a room can take a while.
func (a *App) launchTracker(key string) error {
	a.mu.Lock()
	s, err := a.find(key)
	var how GameTracker
	if t := a.data.Settings.Trackers[s.game]; t != nil {
		how = *t
	}
	exe := a.data.Settings.PopTracker
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if how.Target != "" {
		return a.openApp(how.Target)
	}
	if st, err := os.Stat(exe); how.Pack == "" || err != nil || st.IsDir() {
		return needSetup{s.game}
	}
	if s.server == "" && s.room == "" {
		if s.async == "" || s.async == unsorted {
			return errors.New("Move this slot into an async first, so its server is known.")
		}
		return needServer{s.async}
	}
	if err := a.refresh(s); err != nil && s.server == "" {
		return fmt.Errorf("Couldn't get the room's address: %w", err)
	}
	args := []string{"--load-pack", how.Pack}
	if how.Variant != "" {
		args = append(args, "--pack-variant", how.Variant)
	}
	return a.run(exe, append(args, "--ap-host", s.server, "--ap-slot", s.name)...)
}
