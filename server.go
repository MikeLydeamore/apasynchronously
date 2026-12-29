package main

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML []byte

const unsorted = "unsorted"

type App struct {
	mu       sync.Mutex
	data     *Data
	dataPath string
	token    string
	host     string
	patches  map[string]*Patch

	openPatch func(launcher, patch string) error
	openApp   func(target string) error
	http      *http.Client
	cheese    string

	windows  int
	lastSeen time.Time
}

func randomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

type slotView struct {
	Key    string `json:"key"`
	Player int    `json:"player"`
	Name   string `json:"name"`
	Game   string `json:"game"`
	Server string `json:"server"`
	File   string `json:"file"`
	Notes  string `json:"notes"`
	Done   bool   `json:"done"`
	Manual bool   `json:"manual"`
	Status string `json:"status"`
	Checks int    `json:"checks"`
	Total  int    `json:"total"`
	// ByApp: the slot starts through the program chosen for its game, not a patch.
	ByApp bool `json:"byApp"`
}

type asyncView struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Notes    string     `json:"notes"`
	Tracker  string     `json:"tracker"`
	Suggest  string     `json:"suggest"` // async these patches probably belong to
	Linked   bool       `json:"linked"`
	Archived bool       `json:"archived"`
	Modified time.Time  `json:"modified"`
	Slots    []slotView `json:"slots"`
}

type stateView struct {
	Settings   Settings    `json:"settings"`
	Asyncs     []asyncView `json:"asyncs"`
	ScanError  string      `json:"scanError"`
	LauncherOK bool        `json:"launcherOK"`
}

func (a *App) state() stateView {
	v := stateView{Settings: a.data.Settings, Asyncs: []asyncView{}}
	patches, err := scan(a.data.Settings.OutputDir)
	if err != nil {
		v.ScanError = err.Error()
	}
	a.link(patches)
	a.patches = patches
	if st, err := os.Stat(a.data.Settings.Launcher); err == nil && !st.IsDir() {
		v.LauncherOK = true
	}

	groups := map[string]*asyncView{}
	group := func(id string) *asyncView {
		if g := groups[id]; g != nil {
			return g
		}
		g := &asyncView{ID: id, Slots: []slotView{}}
		if m := a.data.Asyncs[id]; m != nil {
			g.Name, g.Notes, g.Archived, g.Tracker = m.Name, m.Notes, m.Archived, m.Tracker
		}
		groups[id] = g
		return g
	}
	meta := func(key string) SlotMeta {
		if m := a.data.Slots[key]; m != nil {
			return *m
		}
		return SlotMeta{}
	}
	for id := range a.data.Asyncs {
		if strings.HasPrefix(id, "user:") {
			group(id) // asyncs the user created stay visible while empty
		}
	}
	for key, p := range patches {
		m := meta(key)
		id := m.Async
		if id == "" {
			id = unsorted
			if p.Multiworld != "" {
				id = "mw:" + p.Multiworld
			}
		}
		g := group(id)
		if p.Modified.After(g.Modified) {
			g.Modified = p.Modified
		}
		s := slotView{Key: key, Player: p.Player, Name: p.Name, Game: p.Game,
			Server: p.Server, File: filepath.Base(p.Path), Notes: m.Notes, Done: m.Done, ByApp: !p.launchable()}
		a.addProgress(&s)
		g.Slots = append(g.Slots, s)
	}
	for key, i := range a.data.Imported {
		if patches[key] != nil {
			continue
		}
		m := meta(key)
		id := m.Async
		if id == "" {
			id = i.Async
		}
		s := slotView{Key: key, Player: i.Player, Name: i.Name, Game: i.Game, Notes: m.Notes, Done: m.Done, ByApp: true}
		a.addProgress(&s)
		g := group(id)
		g.Slots = append(g.Slots, s)
	}
	for key, s := range a.data.Manual {
		m := meta(key)
		id := m.Async
		if id == "" {
			id = s.Async
		}
		g := group(id)
		g.Slots = append(g.Slots, slotView{Key: key, Name: s.Name, Game: s.Game, Notes: m.Notes, Done: m.Done, Manual: true, ByApp: true})
	}
	for _, m := range a.data.Asyncs {
		if g := groups[m.SameAs]; m.SameAs != "" && g != nil {
			g.Linked = true
		}
	}
	for _, g := range groups {
		g.Suggest = a.suggest(g)
		sort.Slice(g.Slots, func(i, j int) bool {
			x, y := g.Slots[i], g.Slots[j]
			if x.Manual != y.Manual {
				return y.Manual
			}
			if x.Player != y.Player {
				return x.Player < y.Player
			}
			return x.Name+x.Key < y.Name+y.Key
		})
		v.Asyncs = append(v.Asyncs, *g)
	}
	sort.Slice(v.Asyncs, func(i, j int) bool {
		x, y := v.Asyncs[i], v.Asyncs[j]
		if !x.Modified.Equal(y.Modified) {
			return x.Modified.After(y.Modified)
		}
		return x.ID < y.ID
	})
	return v
}

// link gives patches the key of the CheeseTracker slot they belong to. Patches handed out by a
// host are named after the seed, which CheeseTracker doesn't know, so the user confirms the match.
func (a *App) link(patches map[string]*Patch) {
	for key, p := range patches {
		target := ""
		if as := a.data.Asyncs["mw:"+p.Multiworld]; as != nil {
			target = as.SameAs
		}
		if m := a.data.Slots[key]; m != nil && m.Async != "" {
			target = m.Async
		}
		slot := strings.TrimPrefix(target, "mw:") + "/P" + strconv.Itoa(p.Player)
		if target == "" || slot == key || !sameSlot(a.data.Imported[slot], p.Player, p.Name) {
			continue
		}
		delete(patches, key)
		if old := patches[slot]; old == nil || p.Modified.After(old.Modified) {
			q := *p
			q.Key, q.Multiworld = slot, strings.TrimPrefix(target, "mw:")
			patches[slot] = &q
		}
	}
}

func sameSlot(i *ImportedSlot, player int, name string) bool {
	clean := func(s string) string { return strings.ToLower(reUnsafe.ReplaceAllString(s, "_")) }
	return i != nil && i.Player == player && clean(i.Name) == clean(name)
}

// suggest finds the one CheeseTracker async that every patch in g fits.
func (a *App) suggest(g *asyncView) string {
	if !strings.HasPrefix(g.ID, "mw:") || g.Tracker != "" {
		return ""
	}
	found := ""
	for id, as := range a.data.Asyncs {
		if as.Tracker == "" || as.Archived {
			continue
		}
		fits := len(g.Slots) > 0
		for _, s := range g.Slots {
			fits = fits && sameSlot(a.data.Imported[strings.TrimPrefix(id, "mw:")+"/P"+strconv.Itoa(s.Player)], s.Player, s.Name)
		}
		if fits && found != "" {
			return "" // more than one candidate: don't guess
		}
		if fits {
			found = id
		}
	}
	return found
}

// addProgress fills in what CheeseTracker knows about a slot.
func (a *App) addProgress(s *slotView) {
	i := a.data.Imported[s.Key]
	if i == nil {
		return
	}
	s.Checks, s.Total, s.Status, s.Game, s.Name = i.Done, i.Total, i.Status, i.Game, i.Name
	if as := a.data.Asyncs[i.Async]; as != nil && as.Server != "" {
		s.Server = as.Server // the port in an old patch may be out of date
	}
}

type action struct {
	Do    string `json:"do"`
	ID    string `json:"id"`
	Value string `json:"value"`
	Async string `json:"async"`
	Name  string `json:"name"`
	Game  string `json:"game"`
	On    bool   `json:"on"`

	OutputDir string `json:"outputDir"`
	Launcher  string `json:"launcher"`
}

// cleanPath accepts paths pasted from Explorer's "Copy as path", which adds quotes.
func cleanPath(s string) string { return strings.Trim(strings.TrimSpace(s), `"`) }

func (a *App) apply(q action) error {
	async := func() *Async {
		if a.data.Asyncs[q.ID] == nil {
			a.data.Asyncs[q.ID] = &Async{}
		}
		return a.data.Asyncs[q.ID]
	}
	slot := func() *SlotMeta {
		if a.data.Slots[q.ID] == nil {
			a.data.Slots[q.ID] = &SlotMeta{}
		}
		return a.data.Slots[q.ID]
	}
	switch q.Do {
	case "settings":
		a.data.Settings.OutputDir = cleanPath(q.OutputDir)
		a.data.Settings.Launcher = cleanPath(q.Launcher)
	case "asyncName":
		async().Name = strings.TrimSpace(q.Value)
	case "asyncNotes":
		async().Notes = q.Value
	case "asyncSame":
		if to := a.data.Asyncs[q.Async]; to == nil || to.Tracker == "" || q.Async == q.ID {
			return errors.New("That async isn't from CheeseTracker.")
		}
		async().SameAs = q.Async
	case "asyncUnlink":
		for _, m := range a.data.Asyncs {
			if m.SameAs == q.ID {
				m.SameAs = ""
			}
		}
	case "asyncArchive":
		async().Archived = q.On
	case "asyncNew":
		if strings.TrimSpace(q.Name) == "" {
			return errors.New("Give the async a name.")
		}
		a.data.Asyncs["user:"+randomID()] = &Async{Name: strings.TrimSpace(q.Name)}
	case "slotNotes":
		slot().Notes = q.Value
	case "slotDone":
		slot().Done = q.On
	case "slotMove":
		slot().Async = q.Async
	case "slotNew":
		if strings.TrimSpace(q.Name) == "" || strings.TrimSpace(q.Game) == "" || q.Async == "" {
			return errors.New("A slot needs a name, a game and an async.")
		}
		a.data.Manual["manual:"+randomID()] = &ManualSlot{Async: q.Async, Name: strings.TrimSpace(q.Name), Game: strings.TrimSpace(q.Game)}
	case "slotRemove":
		if a.data.Manual[q.ID] == nil {
			return errors.New("Only slots you added by hand can be removed here.")
		}
		delete(a.data.Manual, q.ID)
		delete(a.data.Slots, q.ID)
	case "gameApp":
		if t := cleanPath(q.Value); t != "" {
			a.data.Settings.GameApps[q.Game] = t
		} else {
			delete(a.data.Settings.GameApps, q.Game)
		}
	case "cheese":
		if err := a.importCheese(q.Value, q.Name); err != nil {
			return err
		}
	case "launch":
		return a.launch(q.ID)
	default:
		return fmt.Errorf("unknown action %q", q.Do)
	}
	return a.data.save(a.dataPath)
}

// needApp tells the window to ask how a game starts.
type needApp struct{ game string }

func (e needApp) Error() string { return "Choose how to start " + e.game + " first." }

func (a *App) launch(key string) error {
	p, imported := a.patches[key], a.data.Imported[key]
	if p != nil && p.launchable() {
		return a.launchPatch(p.Path)
	}
	game := ""
	switch {
	case imported != nil:
		game = imported.Game
	case p != nil:
		game = p.Game
	case a.data.Manual[key] != nil:
		game = a.data.Manual[key].Game
	default:
		return errors.New("That patch is no longer in the output folder. Refresh and try again.")
	}
	if target := a.data.Settings.GameApps[game]; target != "" {
		return a.openApp(target)
	}
	if imported != nil && p == nil {
		file, err := a.fetchPatch(key, imported)
		if err == nil {
			return a.launchPatch(file)
		}
		if !errors.Is(err, errNoPatch) {
			return fmt.Errorf("Couldn't download the patch: %w", err)
		}
	}
	return needApp{game}
}

func (a *App) launchPatch(file string) error {
	if _, err := os.Stat(file); err != nil {
		return fmt.Errorf("Can't open the patch: %w", err)
	}
	if st, err := os.Stat(a.data.Settings.Launcher); err != nil || st.IsDir() {
		return errors.New("Archipelago Launcher wasn't found. Set its location in Settings.")
	}
	return a.openPatch(a.data.Settings.Launcher, file)
}

func (a *App) authorised(r *http.Request, token string) bool {
	// The Host check stops other websites reaching this server through DNS rebinding.
	return r.Host == a.host && subtle.ConstantTimeCompare([]byte(token), []byte(a.token)) == 1
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (a *App) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" || !a.authorised(r, r.URL.Query().Get("t")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(indexHTML)
	})
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		if !a.authorised(r, r.Header.Get("X-Token")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if r.Method == http.MethodPost {
			var q action
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q); err != nil {
				reply(w, 400, map[string]string{"error": err.Error()})
				return
			}
			if err := a.apply(q); err != nil {
				out := map[string]string{"error": err.Error()}
				if n, ok := err.(needApp); ok {
					out["needApp"] = n.game
				}
				reply(w, 400, out)
				return
			}
		}
		reply(w, 200, a.state())
	})
	// A patch dropped onto the window.
	mux.HandleFunc("/patch", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !a.authorised(r, r.Header.Get("X-Token")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if _, err := a.savePatch(r.URL.Query().Get("name"), r.Body); err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, a.state())
	})
	// Held open by each window, so the app can quit once the last one closes.
	mux.HandleFunc("/alive", func(w http.ResponseWriter, r *http.Request) {
		if !a.authorised(r, r.URL.Query().Get("t")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		a.window(1)
		defer a.window(-1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": hello\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	return mux
}

func (a *App) window(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.windows += n
	a.lastSeen = time.Now()
}

func (a *App) idle(d time.Duration) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.windows == 0 && time.Since(a.lastSeen) > d
}
