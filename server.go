package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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

//go:embed font/jersey-15.woff2
var fontWOFF2 []byte

// The window's icon. The program file has the same one, from icon_windows_amd64.syso.
//
//go:embed icon.ico
var iconICO []byte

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
	run       func(exe string, args ...string) error
	waits     []time.Duration // see wakeWaits
	rooms     map[string]*room
	roomsMu   sync.Mutex
	http      *http.Client
	steam     func() string // finds steam.exe
	rcon      string        // see factorioRCON
	factorio  sync.Mutex    // held while starting a Factorio slot
	cheese    string

	exe      string        // this program's file
	updating sync.Mutex    // held while checking for or installing an update
	restart  chan struct{} // an update is in place, ready to start
	quit     chan struct{} // closed when the server stops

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
	Active string `json:"lastActivity"`
	// StillBK: the slot is BK on CheeseTracker, so Still BK can be pressed. Checked is when it last was.
	// CanMark: the slot can be marked BK or not BK there.
	CanMark bool   `json:"canMark"`
	StillBK bool   `json:"stillBK"`
	Checked string `json:"lastChecked"`
	// ByApp: the slot starts through the program chosen for its game, not a patch.
	ByApp bool `json:"byApp"`
}

type asyncView struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Notes    string     `json:"notes"`
	Tracker  string     `json:"tracker"`
	Password string     `json:"password"`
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
	Version    string      `json:"version"`
	Update     string      `json:"update"` // a newer version that can be installed
	CheckDue   bool        `json:"checkDue"`
}

func (a *App) state() stateView {
	v := stateView{Settings: a.data.Settings, Asyncs: []asyncView{}, Version: version, CheckDue: a.checkDue()}
	if newer(a.data.Update.Latest, version) {
		v.Update = a.data.Update.Latest
	}
	patches, err := scan(a.data.Settings.OutputDir)
	if err != nil {
		v.ScanError = err.Error()
	}
	for key, p := range patches {
		if m := a.data.Slots[p.OldKey]; m != nil && a.data.Slots[key] == nil {
			a.data.Slots[key] = m // Factorio mods used to be known by their filename
			delete(a.data.Slots, p.OldKey)
		}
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
			g.Name, g.Notes, g.Archived, g.Tracker, g.Password = m.Name, m.Notes, m.Archived, m.Tracker, m.Password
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
	s.Checks, s.Total, s.Status, s.Active, s.Game, s.Name = i.Done, i.Total, i.Status, i.Active, i.Game, i.Name
	s.CanMark, s.StillBK, s.Checked = i.canMark(), i.canStillBK(), i.Checked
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

	Mods       []string `json:"mods"`
	Client     *string  `json:"client"`
	Pack       string   `json:"pack"`
	Variant    string   `json:"variant"`
	Version    string   `json:"version"`
	PopTracker *string  `json:"popTracker"`
	OutputDir  string   `json:"outputDir"`
	Launcher   string   `json:"launcher"`
}

// cleanPath accepts paths pasted from Explorer's "Copy as path", which adds quotes.
func cleanPath(s string) string { return strings.Trim(strings.TrimSpace(s), `"`) }

// cleanTheme allows "light" and "dark". Anything else follows Windows.
func cleanTheme(s string) string {
	if s == "light" || s == "dark" {
		return s
	}
	return ""
}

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
		if err := a.setPopTracker(q.PopTracker); err != nil {
			return err
		}
	case "theme":
		a.data.Settings.Theme = cleanTheme(q.Value)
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
	case "slotMods":
		mods := append([]string{}, q.Mods...)
		slot().Mods = &mods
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
		} else if q.Client != nil && cleanPath(*q.Client) != "" {
			a.data.Settings.GameApps[q.Game] = ""
		} else {
			delete(a.data.Settings.GameApps, q.Game)
		}
		if q.Client != nil {
			a.data.Settings.GameClients[q.Game] = cleanPath(*q.Client)
		}
	case "cheese":
		if err := a.importCheese(q.Value, q.Name); err != nil {
			return err
		}
	case "asyncPassword":
		async().Password = strings.TrimSpace(q.Value)
	case "asyncServer":
		addr := strings.TrimSpace(q.Value)
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return errors.New("Enter the address with its port, like archipelago.gg:12345.")
		}
		async().Server = addr
	case "popTracker":
		if err := a.setPopTracker(&q.Value); err != nil {
			return err
		}
	case "gameTracker":
		a.data.Settings.Trackers[q.Game] = &GameTracker{Pack: q.Pack, Variant: q.Variant, Version: q.Version, Target: cleanPath(q.Value)}
	default:
		return fmt.Errorf("unknown action %q", q.Do)
	}
	return a.data.save(a.dataPath)
}

func (a *App) setPopTracker(p *string) error {
	if p == nil {
		return nil
	}
	exe := cleanPath(*p)
	if st, err := os.Stat(exe); err == nil && st.IsDir() {
		exe = filepath.Join(exe, "poptracker.exe")
	}
	if _, err := os.Stat(exe); exe != "" && err != nil {
		return errors.New("PopTracker wasn't found at that location.")
	}
	a.data.Settings.PopTracker = exe
	return nil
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
		// The theme is in the page from the start, so a dark window never flashes white.
		a.mu.Lock()
		theme := a.data.Settings.Theme
		a.mu.Unlock()
		w.Write(bytes.Replace(indexHTML, []byte(`data-theme=""`), []byte(`data-theme="`+cleanTheme(theme)+`"`), 1))
	})
	mux.HandleFunc("/font.woff2", func(w http.ResponseWriter, r *http.Request) {
		if r.Host != a.host {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "font/woff2")
		w.Write(fontWOFF2)
	})
	mux.HandleFunc("/icon.ico", func(w http.ResponseWriter, r *http.Request) {
		if r.Host != a.host {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/x-icon")
		w.Write(iconICO)
	})
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		if !a.authorised(r, r.Header.Get("X-Token")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPost {
			var q action
			err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q)
			if err == nil && q.Do == "launch" {
				err = a.launch(q.ID)
			} else if err == nil && q.Do == "tracker" {
				err = a.launchTracker(q.ID)
			} else if err == nil && q.Do == "markBK" {
				err = a.markBK(q.ID, q.Value)
			} else if err == nil && q.Do == "checkUpdate" {
				err = a.checkUpdate(q.On)
			} else if err == nil && q.Do == "update" {
				err = a.installUpdate()
			} else if err == nil {
				a.mu.Lock()
				err = a.apply(q)
				a.mu.Unlock()
			}
			if err != nil {
				out := map[string]string{"error": err.Error()}
				switch n := err.(type) {
				case needApp:
					out["needApp"] = n.game
				case needMods:
					out["needMods"] = n.key
				case needSetup:
					out["needSetup"] = n.game
				case needServer:
					out["needServer"] = n.async
				}
				reply(w, 400, out)
				return
			}
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		reply(w, 200, a.state())
	})
	mux.HandleFunc("/packs", func(w http.ResponseWriter, r *http.Request) {
		if !a.authorised(r, r.Header.Get("X-Token")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		a.mu.Lock()
		exe := a.data.Settings.PopTracker
		a.mu.Unlock()
		packs, likely := packsFor(r.URL.Query().Get("game"), listPacks(packDirs(exe)))
		reply(w, 200, map[string]any{"packs": packs, "likely": likely})
	})
	mux.HandleFunc("/mods", func(w http.ResponseWriter, r *http.Request) {
		if !a.authorised(r, r.Header.Get("X-Token")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		f, err := a.factorioSlot(r.URL.Query().Get("id"))
		if err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"mods": f.choices(), "folder": f.serverMods()})
	})
	mux.HandleFunc("/connect", func(w http.ResponseWriter, r *http.Request) {
		if !a.authorised(r, r.Header.Get("X-Token")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		text, auto, err := a.connectText(r.URL.Query().Get("id"))
		if err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"text": text, "auto": auto})
	})
	// A patch dropped onto the window.
	mux.HandleFunc("/patch", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !a.authorised(r, r.Header.Get("X-Token")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if _, err := savePatch(a.data.Settings.OutputDir, r.URL.Query().Get("name"), r.Body); err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, a.state())
	})
	// Held open by each window, so the app can quit once the last one closes. The version tells
	// a window that it has reconnected to an updated app.
	mux.HandleFunc("/alive", func(w http.ResponseWriter, r *http.Request) {
		if !a.authorised(r, r.URL.Query().Get("t")) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		a.window(1)
		defer a.window(-1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "retry: 500\ndata: %s\n\n", version)
		w.(http.Flusher).Flush()
		a.mu.Lock()
		quit := a.quit
		a.mu.Unlock()
		select {
		case <-r.Context().Done():
		case <-quit:
		}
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
