package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Playing a Factorio slot takes two copies of Factorio with the same mods: a server, which the slot's
// Archipelago client starts, and the game, which joins it. The server always loads the mods folder of
// its own copy, so the app switches the mods in there. The game gets a folder for each slot, so the
// user's normal mods are never touched.

// factorioWorld is an Archipelago world that is played this way.
type factorioWorld struct {
	client  string // its name in the Archipelago Launcher
	section string // its settings in Archipelago's host.yaml
	folder  string // where its server keeps its files, inside Archipelago's folder. "" means with the server's program.
	// auto: the client can be given an address when it starts. The others connect before their server is
	// ready, which fails, and retrying at the wrong moment could make them start a new map.
	auto bool
}

const factorioSAWS = "Factorio - Space Age Without Space"

var factorioWorlds = map[string]factorioWorld{
	"Factorio":            {"Factorio Client", "factorio_options", "factorio", false},
	factorioSAWS:          {"Factorio - Space Age Without Space Client", "factorio_saws_options", "factorio_saws", true},
	"Factorio: Space Age": {"Factorio: Space Age Client", "factorio_space_age_options", "", false},
}

// factorioBuiltins are the mods that come with the expansion. The rest of it needs the recycler since 2.1.
var factorioBuiltins = []string{"elevated-rails", "quality", "recycler", "space-age"}

const (
	factorioSteamID  = "427520"
	factorioRCON     = "127.0.0.1:24242" // open while any slot's server runs
	factorioModsSite = "https://mods.factorio.com/mod/"
)

// factorioWait is how long a server may take to load its mods, twice, and create its map.
var factorioWait, factorioPoll = 5 * time.Minute, time.Second

// needMods tells the window to ask which mods a slot uses.
type needMods struct{ key string }

func (e needMods) Error() string { return "Choose the mods for this slot first." }

// factorioMod is one version of a mod, in a zip.
type factorioMod struct {
	Name     string   `json:"name"`
	Version  string   `json:"version"`
	Title    string   `json:"title"`
	Factorio string   `json:"factorio_version"`
	Deps     []string `json:"dependencies"`
	path     string
}

func readFactorioMod(file string) *factorioMod {
	z, err := zip.OpenReader(file)
	if err != nil {
		return nil
	}
	defer z.Close()
	for _, f := range z.File {
		if path.Base(f.Name) != "info.json" || strings.Count(f.Name, "/") != 1 {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil
		}
		defer r.Close()
		m := factorioMod{path: file}
		if json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&m) != nil || m.Name == "" || m.Version == "" || strings.ContainsAny(m.Name+m.Version, `/\`) {
			return nil
		}
		return &m
	}
	return nil
}

// file is the name Factorio requires the zip to have.
func (m *factorioMod) file() string { return m.Name + "_" + m.Version + ".zip" }

type factorioDep struct{ kind, name, op, version string }

var reFactorioDep = regexp.MustCompile(`^\s*(!|\?|\(\?\)|~|\+)?\s*([^<>=]+?)\s*(?:(<=|>=|=|<|>)\s*([\d.]+)\s*)?$`)

func (m *factorioMod) deps() (all []factorioDep) {
	for _, d := range m.Deps {
		if p := reFactorioDep.FindStringSubmatch(d); p != nil {
			all = append(all, factorioDep{p[1], p[2], p[3], p[4]})
		}
	}
	return all
}

func (d factorioDep) needed() bool { return d.kind == "" || d.kind == "~" }

func (d factorioDep) allows(version string) bool {
	less, more := versionLess(version, d.version), versionLess(d.version, version)
	switch d.op {
	case "=":
		return !less && !more
	case ">=":
		return !less
	case "<=":
		return !more
	case "<":
		return less
	case ">":
		return more
	}
	return true
}

func (d factorioDep) String() string { return strings.TrimSpace(d.name + " " + d.op + " " + d.version) }

func isFactorioBuiltin(name string) bool {
	return name == "base" || slices.Contains(factorioBuiltins, name)
}

// factorioMods lists the mods in some folders that work with a version of Factorio, such as "2.0".
func factorioMods(version string, dirs ...string) map[string][]*factorioMod {
	found := map[string][]*factorioMod{}
	for _, dir := range dirs {
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if f.IsDir() || !strings.EqualFold(filepath.Ext(f.Name()), ".zip") || strings.HasPrefix(f.Name(), "AP-") {
				continue
			}
			if m := readFactorioMod(filepath.Join(dir, f.Name())); m != nil && m.Factorio == version {
				found[m.Name] = append(found[m.Name], m)
			}
		}
	}
	return found
}

// missingMod is a mod that a slot needs and the user has to download.
type missingMod struct {
	factorioDep
	by string
}

// pickMods finds the slot's mod, the extra ones and everything they need. builtins are the parts of the
// expansion to switch on. extras can name those too.
func pickMods(slot *factorioMod, extras []string, have map[string][]*factorioMod) (mods []*factorioMod, builtins map[string]bool, missing *missingMod) {
	picked := map[string]*factorioMod{slot.Name: slot}
	// Each round takes in what the last one's mods need, until nothing changes.
	for range 50 {
		wants, by := map[string][]factorioDep{}, map[string]string{}
		builtins, missing = map[string]bool{}, nil
		for _, name := range extras {
			wants[name] = append(wants[name], factorioDep{kind: "+", name: name})
		}
		for _, m := range picked {
			for _, d := range m.deps() {
				if d.needed() || d.kind == "+" {
					wants[d.name] = append(wants[d.name], d)
				}
				if d.needed() {
					by[d.name] = m.Name
				}
			}
		}
		next := map[string]*factorioMod{slot.Name: slot}
		for name, deps := range wants {
			if isFactorioBuiltin(name) {
				builtins[name] = true
				continue
			}
			var best *factorioMod
			for _, m := range have[name] {
				ok := best == nil || versionLess(best.Version, m.Version)
				for _, d := range deps {
					ok = ok && d.allows(m.Version)
				}
				if ok {
					best = m
				}
			}
			if best != nil {
				next[name] = best
				continue
			}
			for _, d := range deps {
				if d.needed() && (missing == nil || d.name < missing.name) {
					missing = &missingMod{d, by[name]}
				}
			}
		}
		same := len(next) == len(picked)
		for name, m := range next {
			same = same && picked[name] == m
		}
		picked = next
		if same {
			break
		}
	}
	if builtins["space-age"] {
		builtins["quality"], builtins["elevated-rails"] = true, true
	}
	if builtins["quality"] {
		builtins["recycler"] = true
	}
	for _, m := range picked {
		mods = append(mods, m)
	}
	sort.Slice(mods, func(i, j int) bool { return mods[i].Name < mods[j].Name })
	return mods, builtins, missing
}

type modListEntry struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Version string `json:"version,omitempty"`
}

type modList struct {
	Mods []modListEntry `json:"mods"`
}

func readModList(dir string) (l modList) {
	b, _ := os.ReadFile(filepath.Join(dir, "mod-list.json"))
	json.Unmarshal(b, &l)
	return l
}

// installMods makes a mods folder load exactly these mods. Others in there stay, switched off.
func installMods(dir string, mods []*factorioMod, builtins map[string]bool) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	list, seen := modList{[]modListEntry{{Name: "base", Enabled: true}}}, map[string]bool{"base": true}
	add := func(e modListEntry) {
		if !seen[e.Name] {
			seen[e.Name] = true
			list.Mods = append(list.Mods, e)
		}
	}
	for _, name := range factorioBuiltins {
		add(modListEntry{Name: name, Enabled: builtins[name]})
	}
	for _, m := range mods {
		if err := copyMod(m.path, filepath.Join(dir, m.file())); err != nil {
			return err
		}
		add(modListEntry{Name: m.Name, Enabled: true, Version: m.Version})
	}
	// Factorio switches on any mod that its list doesn't mention.
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		name := f.Name()
		if f.IsDir() {
			var m factorioMod
			b, _ := os.ReadFile(filepath.Join(dir, name, "info.json"))
			if json.Unmarshal(b, &m) != nil || m.Name == "" {
				continue
			}
			name = m.Name
		} else if !strings.EqualFold(filepath.Ext(name), ".zip") {
			continue
		} else if i := strings.LastIndex(name, "_"); i > 0 {
			name = name[:i]
		}
		add(modListEntry{Name: name})
	}
	for _, e := range readModList(dir).Mods {
		add(modListEntry{Name: e.Name})
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return replaceFile(filepath.Join(dir, "mod-list.json"), b)
}

func replaceFile(dest string, b []byte) error {
	tmp := dest + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

// copyMod copies a mod unless the same file is there already.
func copyMod(from, to string) error {
	src, err := os.Stat(from)
	if err != nil {
		return err
	}
	if dst, err := os.Stat(to); err == nil && (os.SameFile(src, dst) || src.Size() == dst.Size()) {
		return nil
	}
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return replaceFile(to, b)
}

// hostSetting reads one setting from Archipelago's host.yaml, or returns "".
func hostSetting(file, section, key string) string {
	b, _ := os.ReadFile(file)
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimRight(line, " \t\r")
		text := strings.TrimSpace(line)
		if text == "" || text[0] == '#' {
			continue
		}
		if line == text {
			in = text == section+":"
			continue
		}
		v, ok := strings.CutPrefix(text, key+":")
		if !in || !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if s, err := strconv.Unquote(v); err == nil && v[0] == '"' {
			return s
		}
		if len(v) > 1 && v[0] == '\'' && v[len(v)-1] == '\'' {
			return strings.ReplaceAll(v[1:len(v)-1], "''", "'")
		}
		return v
	}
	return ""
}

func iniSetting(file, key string) string {
	b, _ := os.ReadFile(file)
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// factorioRoot is the folder of a copy of Factorio. The program is in bin\x64 in there.
func factorioRoot(exe string) string { return filepath.Dir(filepath.Dir(filepath.Dir(exe))) }

// factorioVersion is a copy's version, such as "2.0.77", or "" if it can't be read.
func factorioVersion(root string) string {
	var m factorioMod
	b, _ := os.ReadFile(filepath.Join(root, "data", "base", "info.json"))
	json.Unmarshal(b, &m)
	return m.Version
}

func inSteam(exe string) bool {
	return strings.Contains(strings.ToLower(filepath.ToSlash(exe)), "/steamapps/")
}

// factorioUserDir is where Factorio keeps its files unless told otherwise, including the user's normal mods.
func factorioUserDir() string {
	conf, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(conf, "Factorio")
}

// factorioServer finds a world's copy of Factorio for the server, and the folder it keeps its files in.
func factorioServer(launcher string, w factorioWorld) (exe, dir string, err error) {
	ap := filepath.Dir(launcher)
	exe = filepath.FromSlash(hostSetting(filepath.Join(ap, "host.yaml"), w.section, "executable"))
	if exe == "" {
		exe = filepath.Join("factorio", "bin", "x64", "factorio")
	}
	if !filepath.IsAbs(exe) {
		exe = filepath.Join(ap, exe)
	}
	if st, err := os.Stat(exe); err == nil && st.IsDir() {
		exe = filepath.Join(exe, "factorio")
	}
	if st, err := os.Stat(exe); err != nil || st.IsDir() {
		exe += ".exe"
	}
	if _, err := os.Stat(exe); err != nil {
		return "", "", fmt.Errorf("The copy of Factorio for the server wasn't found at %s. Set executable under %s in Archipelago's host.yaml.", exe, w.section)
	}
	expand := func(s string) string {
		s = strings.Replace(s, "__PATH__executable__", filepath.Dir(exe), 1)
		return filepath.Clean(filepath.FromSlash(strings.Replace(s, "__PATH__system-write-data__", factorioUserDir(), 1)))
	}
	if w.folder != "" {
		dir = filepath.Join(ap, w.folder)
		if d := iniSetting(filepath.Join(dir, "config", "apconfig.ini"), "write-data"); d != "" {
			dir = expand(d)
		}
	} else {
		dir = factorioRoot(exe)
		config := iniSetting(filepath.Join(dir, "config-path.cfg"), "config-path")
		if inSteam(exe) || iniSetting(filepath.Join(dir, "config-path.cfg"), "use-system-read-write-data-directories") == "true" {
			dir = factorioUserDir()
		} else if config != "" {
			if d := iniSetting(filepath.Join(expand(config), "config.ini"), "write-data"); d != "" {
				dir = expand(d)
			}
		}
	}
	if strings.EqualFold(dir, factorioUserDir()) {
		return "", "", fmt.Errorf("The server and the game would share one Factorio folder, so they can't run together. Download the zip version from factorio.com, extract it, and set it as executable under %s in Archipelago's host.yaml.", w.section)
	}
	return exe, dir, nil
}

// steamFactorio finds the copy that Steam installed.
func steamFactorio(steam string) string {
	dir := filepath.Dir(steam)
	b, _ := os.ReadFile(filepath.Join(dir, "steamapps", "libraryfolders.vdf"))
	libraries := []string{dir}
	for _, m := range regexp.MustCompile(`"path"\s+("(?:[^"\\]|\\.)*")`).FindAllSubmatch(b, -1) {
		if p, err := strconv.Unquote(string(m[1])); err == nil {
			libraries = append(libraries, p)
		}
	}
	for _, l := range libraries {
		root := filepath.Join(l, "steamapps", "common", "Factorio")
		if factorioVersion(root) != "" {
			return root
		}
	}
	return ""
}

// factorioGame works out how to start the copy that the user plays. target is what they chose, if anything.
// Steam's copy has to start through Steam, which otherwise asks about the options every time.
func (a *App) factorioGame(game, target string) (exe string, args []string, version string, err error) {
	if strings.HasPrefix(strings.ToLower(target), "steam:") {
		target = "" // a link can't carry the options
	}
	base := strings.ToLower(filepath.Base(target))
	if target != "" && !inSteam(target) && base != "steam.exe" {
		if st, err := os.Stat(target); err == nil && st.IsDir() {
			target = filepath.Join(target, "bin", "x64", "factorio.exe")
			base = "factorio.exe"
		}
		if _, err := os.Stat(target); err != nil || !strings.HasPrefix(base, "factorio") || filepath.Ext(base) == ".lnk" || filepath.Ext(base) == ".url" {
			return "", nil, "", errors.New("Factorio wasn't found at " + target + ". Choose More, then Factorio program, and enter factorio.exe, or leave it empty to use Steam.")
		}
		return target, nil, factorioVersion(factorioRoot(target)), nil
	}
	steam := target
	if base != "steam.exe" {
		steam = a.steam()
	}
	if steam == "" {
		return "", nil, "", needApp{game}
	}
	root := steamFactorio(steam)
	if root == "" {
		return "", nil, "", needApp{game}
	}
	return steam, []string{"-applaunch", factorioSteamID}, factorioVersion(root), nil
}

// factorioSlot is a slot's mod and where its server is.
type factorioSlot struct {
	*slotInfo
	mod    *factorioMod
	world  factorioWorld
	exe    string // the server's
	dir    string // the server's files
	have   map[string][]*factorioMod
	chosen *[]string
}

func (f *factorioSlot) serverMods() string { return filepath.Join(f.dir, "mods") }

func (a *App) factorioSlot(key string) (*factorioSlot, error) {
	a.mu.Lock()
	s, err := a.find(key)
	launcher, out := a.data.Settings.Launcher, a.data.Settings.OutputDir
	var chosen *[]string
	if m := a.data.Slots[key]; m != nil {
		chosen = m.Mods
	}
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(launcher); err != nil || st.IsDir() {
		return nil, errors.New("Archipelago Launcher wasn't found. Set its location in Settings.")
	}
	f := &factorioSlot{slotInfo: s, chosen: chosen}
	if s.file == "" {
		if s.file, err = a.fetchPatch(out, s); errors.Is(err, errNoPatch) {
			return nil, errors.New("The room has no Factorio mod to download for this slot. If the host sent you one, drop it onto the window.")
		} else if err != nil {
			return nil, fmt.Errorf("Couldn't download the slot's mod: %w", err)
		}
	}
	if f.mod = readFactorioMod(s.file); f.mod == nil {
		return nil, errors.New("Can't read the slot's mod, " + s.file + ".")
	}
	if g := f.mod.game(s.game); g != "" {
		s.game = g
	}
	f.world = factorioWorlds[s.game]
	if f.exe, f.dir, err = factorioServer(launcher, f.world); err != nil {
		return nil, err
	}
	f.have = factorioMods(f.mod.Factorio, f.serverMods(), filepath.Join(factorioUserDir(), "mods"))
	return f, nil
}

// game corrects the game that a slot's mod says it is for. The mods of Space Age Without Space say Factorio.
func (m *factorioMod) game(game string) string {
	if game == "Factorio" && slices.ContainsFunc(m.deps(), func(d factorioDep) bool { return d.needed() && d.name == "SpaceAgeWithoutSpace" }) {
		return factorioSAWS
	}
	return game
}

type modChoice struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	On    bool   `json:"on"`
}

// choices are the mods the user can add to the slot, beside the ones it needs.
func (f *factorioSlot) choices() []modChoice {
	needed, builtins, _ := pickMods(f.mod, nil, f.have)
	skip := map[string]bool{}
	for _, m := range needed {
		skip[m.Name] = true
	}
	for _, d := range f.mod.deps() {
		skip[d.name] = skip[d.name] || d.needed() || d.kind == "!"
	}
	on := map[string]bool{}
	if f.chosen != nil {
		for _, name := range *f.chosen {
			on[name] = true
		}
	} else if _, err := os.Stat(filepath.Join(f.serverMods(), f.mod.file())); err == nil {
		// The slot has been set up by hand, so its map may depend on these.
		for _, e := range readModList(f.serverMods()).Mods {
			on[e.Name] = e.Enabled
		}
	}
	list := []modChoice{}
	for name, label := range map[string]string{"quality": "Quality", "elevated-rails": "Elevated Rails"} {
		if !builtins[name] && !skip[name] {
			list = append(list, modChoice{name, label + " (part of Space Age)", on[name]})
		}
	}
	for name, versions := range f.have {
		if !skip[name] {
			label := versions[0].Title
			if label == "" {
				label = name
			}
			list = append(list, modChoice{name, label, on[name]})
		}
	}
	sort.Slice(list, func(i, j int) bool {
		x, y := isFactorioBuiltin(list[i].Name), isFactorioBuiltin(list[j].Name)
		if x != y {
			return x
		}
		return strings.ToLower(list[i].Label+list[i].Name) < strings.ToLower(list[j].Label+list[j].Name)
	})
	return list
}

var reFactorioSeed = regexp.MustCompile(`^AP-(.+?)-P\d+-`)

// save is the name of the map that the slot's client creates and loads.
func (f *factorioSlot) save(player string) string {
	seed := ""
	if m := reFactorioSeed.FindStringSubmatch(f.mod.Name); m != nil {
		seed = m[1]
	}
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"/\|?*`, r) {
			return -1
		}
		return r
	}, "AP_"+seed+"_"+player) + "_Save.zip"
}

func readShared(file string) string {
	f, err := openShared(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	return string(b)
}

// hosting reports whether a server's log says that it has loaded a map and players can join. A client first
// starts a server only to ask the slot's mod who it is, with a different map.
func hosting(log, save string) bool {
	args := ""
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "Program arguments:") {
			args = line
		}
		if strings.Contains(line, "changing state from(CreatingGame) to(InGame)") {
			return strings.Contains(args, "--start-server") && strings.Contains(args, save)
		}
	}
	return false
}

func (a *App) launchFactorio(key string) error {
	if !a.factorio.TryLock() {
		return errors.New("A Factorio slot is still starting.")
	}
	defer a.factorio.Unlock()
	f, err := a.factorioSlot(key)
	if err != nil {
		return err
	}
	a.mu.Lock()
	target, launcher := a.data.Settings.GameApps[f.game], a.data.Settings.Launcher
	a.mu.Unlock()
	exe, args, version, err := a.factorioGame(f.game, target)
	if err != nil {
		return err
	}
	server := factorioVersion(factorioRoot(f.exe))
	if server != "" && !strings.HasPrefix(server, f.mod.Factorio+".") {
		return fmt.Errorf("This slot's mod is for Factorio %s, but the copy for the server is %s. Install %s there: %s", f.mod.Factorio, server, f.mod.Factorio, factorioRoot(f.exe))
	}
	if server != "" && version != "" && server != version {
		return fmt.Errorf("Your Factorio is %s, but the copy for the server is %s, and they must match. Steam can switch versions under Properties, then Betas. Or choose More, then Factorio program, to play this kind of slot with another copy.", version, server)
	}

	var extras []string
	if f.chosen != nil {
		extras = *f.chosen
	} else if len(f.choices()) > 0 {
		return needMods{key}
	}
	mods, builtins, missing := pickMods(f.mod, extras, f.have)
	if missing != nil {
		return fmt.Errorf("%s needs the mod %s, for Factorio %s. Download it from %s%s and put the zip in %s, then launch again.",
			missing.by, missing.factorioDep, f.mod.Factorio, factorioModsSite, missing.name, f.serverMods())
	}
	folder := filepath.Join(filepath.Dir(a.dataPath), "factorio", reUnsafe.ReplaceAllString(f.mod.Name, "_"))
	if err := installMods(folder, mods, builtins); err != nil {
		return fmt.Errorf("Couldn't set up the slot's mods folder: %w", err)
	}

	log, save := filepath.Join(f.dir, "factorio-current.log"), f.save(f.name)
	if m := readManifest(f.file); m != nil && m.Name != "" {
		save = f.save(m.Name) // the name in the mod, which an alias on CheeseTracker doesn't change
	}
	old := readShared(log)
	if c, err := net.DialTimeout("tcp", a.rcon, 500*time.Millisecond); err == nil {
		c.Close()
		if !hosting(old, save) {
			return errors.New("Another Factorio slot is still running. Close its Factorio Client, then launch this one again.")
		}
	} else {
		if err := installMods(f.serverMods(), mods, builtins); err != nil {
			return fmt.Errorf("Couldn't set up the server's mods folder: %w", err)
		}
		args := []string{f.world.client}
		if f.world.auto {
			a.refresh(f.slotInfo) // without an address the client still opens, and asks for one
			if f.server != "" {
				args = append(args, "--", "--connect", "archipelago://"+f.login())
			}
		}
		if err := a.run(launcher, args...); err != nil {
			return fmt.Errorf("%s didn't open: %w", f.world.client, err)
		}
		if err := waitForServer(log, old, save); err != nil {
			return fmt.Errorf("%w The %s window may say why.", err, f.world.client)
		}
	}

	// The startup settings of the mods must match the server's too.
	settings := filepath.Join(folder, "mod-settings.dat")
	if _, err := os.Stat(settings); err != nil {
		if b, err := os.ReadFile(filepath.Join(f.serverMods(), "mod-settings.dat")); err == nil {
			if err := replaceFile(settings, b); err != nil {
				return err
			}
		}
	}
	if err := a.run(exe, append(args, "--mod-directory", folder, "--mp-connect", "127.0.0.1")...); err != nil {
		return fmt.Errorf("The server is running, but Factorio didn't open: %w", err)
	}
	return nil
}

// waitForServer waits until a log other than old says that the map is ready.
func waitForServer(log, old, save string) error {
	started, _, _ := strings.Cut(old, "\n") // a log's first line is when Factorio started
	for end := time.Now().Add(factorioWait); time.Now().Before(end); time.Sleep(factorioPoll) {
		now := readShared(log)
		if first, _, _ := strings.Cut(now, "\n"); first != started && hosting(now, save) {
			return nil
		}
	}
	return fmt.Errorf("The Factorio server didn't get ready within %d minutes.", int(factorioWait.Minutes()))
}
