package main

import (
	"archive/zip"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeMod writes a Factorio mod, and marks it as a slot's if player isn't empty.
func writeMod(t *testing.T, dir, file string, m factorioMod, player string) {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	f, err := os.Create(filepath.Join(dir, file))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z := zip.NewWriter(f)
	w, _ := z.Create(m.Name + "_" + m.Version + "/info.json")
	json.NewEncoder(w).Encode(m)
	if player != "" {
		w, _ = z.Create("archipelago.json")
		json.NewEncoder(w).Encode(map[string]any{"game": "Factorio", "player": 1, "player_name": player, "server": ""})
	}
	z.Close()
}

var (
	vanillaDeps = []string{"base >= 2.0.28", "? quality >= 2.0.28", "! space-age", "? factory-levels"}
	sawsDeps    = []string{"base >= 2.0.20", "space-age >= 2.0.20", "SpaceAgeWithoutSpace >= 0.0.10"}
)

func writeFactorio(t *testing.T, root, version string) string {
	t.Helper()
	exe := filepath.Join(root, "bin", "x64", "factorio.exe")
	for f, text := range map[string]string{exe: "", filepath.Join(root, "data", "base", "info.json"): `{"version":"` + version + `"}`} {
		os.MkdirAll(filepath.Dir(f), 0o755)
		if err := os.WriteFile(f, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return exe
}

type factorioRun struct {
	exe  string
	args []string
}

// newFactorio sets up Archipelago's copy, Steam's copy, and a client whose server gets ready at once.
func newFactorio(t *testing.T) (a *App, ap string, runs *[]factorioRun) {
	a, runs = newApp(t), &[]factorioRun{}
	ap = filepath.Dir(a.data.Settings.Launcher)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(ap, "config")) // the user's own Factorio folder
	t.Setenv("AppData", filepath.Join(ap, "config"))
	writeFactorio(t, filepath.Join(ap, "server"), "2.0.77")
	os.WriteFile(filepath.Join(ap, "host.yaml"), []byte("factorio_options:\n  # a comment\n  executable: \"server/bin/x64/factorio\"\nfactorio_saws_options:\n  executable: 'server/bin/x64/factorio.exe'\n"), 0o644)
	steam := filepath.Join(ap, "Steam", "steam.exe")
	os.MkdirAll(filepath.Dir(steam), 0o755)
	os.WriteFile(steam, nil, 0o755)
	writeFactorio(t, filepath.Join(ap, "Steam", "steamapps", "common", "Factorio"), "2.0.77")
	a.steam = func() string { return steam }
	a.rcon = "127.0.0.1:1"
	wait, poll := factorioWait, factorioPoll
	factorioWait, factorioPoll = time.Second, time.Millisecond
	t.Cleanup(func() { factorioWait, factorioPoll = wait, poll })
	a.run = func(exe string, args ...string) error {
		*runs = append(*runs, factorioRun{exe, args})
		for _, w := range factorioWorlds {
			if args[0] == w.client {
				os.MkdirAll(filepath.Join(ap, w.folder), 0o755)
				os.WriteFile(filepath.Join(ap, w.folder, "factorio-current.log"), []byte(serverLog(time.Now().String(), "AP_99_Insane F_Save.zip")), 0o644)
			}
		}
		return nil
	}
	return a, ap, runs
}

func serverLog(when, save string) string {
	return "   0.000 " + when + "; Factorio 2.0.77\n   0.014 Program arguments: \"factorio\" \"--start-server\" \"/saves/Archipelago/" + save +
		"\" \n   0.580 Info ServerMultiplayerManager.cpp:808: updateTick(0) changing state from(CreatingGame) to(InGame)\n"
}

func enabled(dir string) (on []string) {
	for _, e := range readModList(dir).Mods {
		if e.Enabled {
			on = append(on, strings.TrimSuffix(e.Name+"_"+e.Version, "_"))
		}
	}
	slices.Sort(on)
	return on
}

func TestFactorioSlots(t *testing.T) {
	a, ap, runs := newFactorio(t)
	out := a.data.Settings.OutputDir
	slot := factorioMod{Name: "AP-99-P1-Insane F", Version: "0.6.6", Factorio: "2.0", Deps: vanillaDeps}
	writeMod(t, out, slot.file(), slot, "Insane F")
	saws := factorioMod{Name: "AP-99-P1-Insane F", Version: "0.9.5", Factorio: "2.0", Deps: sawsDeps}
	saws.Name = "AP-77-P1-Insane F"
	writeMod(t, out, saws.file(), saws, "Insane F")

	// The user's own mods, one of them in two versions, and one for another Factorio.
	mine := filepath.Join(ap, "config", "Factorio", "mods")
	for _, m := range []factorioMod{
		{Name: "rate-calculator", Version: "3.2.0", Factorio: "2.0", Title: "Rate Calculator", Deps: []string{"base", "flib = 0.15.0"}},
		{Name: "flib", Version: "0.15.0", Factorio: "2.0"}, {Name: "flib", Version: "0.16.0", Factorio: "2.0"},
		{Name: "future", Version: "1.0.0", Factorio: "2.1"},
	} {
		writeMod(t, mine, m.file(), m, "")
	}
	server := filepath.Join(ap, "factorio", "mods")
	os.MkdirAll(server, 0o755)
	os.WriteFile(filepath.Join(server, "stray_1.0.0.zip"), []byte("not in the list"), 0o644)

	v := a.state()
	if g := find(v, "mw:99"); g == nil || g.Slots[0].Game != "Factorio" {
		t.Fatalf("%+v", v.Asyncs)
	}
	if g := find(v, "mw:77"); g == nil || g.Slots[0].Game != factorioSAWS {
		t.Fatalf("the mod says Factorio, but needs Space Age Without Space: %+v", v.Asyncs)
	}

	if _, ok := a.launch("99/P1").(needMods); !ok || len(*runs) > 0 {
		t.Fatal("the first launch should ask for mods")
	}
	f, err := a.factorioSlot("99/P1")
	if err != nil {
		t.Fatal(err)
	}
	want := []modChoice{{"elevated-rails", "Elevated Rails (part of Space Age)", false}, {"quality", "Quality (part of Space Age)", false}, {"flib", "flib", false}, {"rate-calculator", "Rate Calculator", false}}
	if got := f.choices(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}

	if err := a.apply(action{Do: "slotMods", ID: "99/P1", Mods: []string{"rate-calculator"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.launch("99/P1"); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(ap, "factorio", "AP-99-P1-Insane_F")
	if got := *runs; len(got) != 2 || !reflect.DeepEqual(got[0].args, []string{"Factorio Client"}) ||
		!reflect.DeepEqual(got[1].args, []string{"-applaunch", "427520", "--mod-directory", folder, "--mp-connect", "127.0.0.1"}) {
		t.Fatalf("%+v", got)
	}
	on := []string{"AP-99-P1-Insane F_0.6.6", "base", "flib_0.15.0", "rate-calculator_3.2.0"}
	for _, dir := range []string{folder, server} {
		if got := enabled(dir); !reflect.DeepEqual(got, on) {
			t.Errorf("%s: %v", dir, got)
		}
	}
	if l := readModList(server).Mods; !slices.Contains(l, modListEntry{Name: "stray"}) || !slices.Contains(l, modListEntry{Name: "space-age"}) {
		t.Errorf("a mod outside the list would be switched on: %+v", l)
	}
	if _, err := os.Stat(filepath.Join(mine, "mod-list.json")); err == nil {
		t.Error("the user's own mods were touched")
	}

	// A map that is running already is joined again. Another slot's isn't disturbed.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	a.rcon, *runs = ln.Addr().String(), nil
	if err := a.launch("99/P1"); err != nil || len(*runs) != 1 {
		t.Fatal(err, *runs)
	}
	a.apply(action{Do: "slotMods", ID: "77/P1"})
	if err := a.launch("77/P1"); err == nil || !strings.Contains(err.Error(), "mods.factorio.com/mod/SpaceAgeWithoutSpace") {
		t.Fatal(err)
	}
	needed := factorioMod{Name: "SpaceAgeWithoutSpace", Version: "0.0.12", Factorio: "2.0", Deps: []string{"space-age"}}
	writeMod(t, mine, needed.file(), needed, "")
	if err := a.launch("77/P1"); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatal(err)
	}
}

func TestSpaceAgeWithoutSpaceConnectsByItself(t *testing.T) {
	a, ap, runs := newFactorio(t)
	saws := factorioMod{Name: "AP-99-P1-Insane F", Version: "0.9.5", Factorio: "2.0", Deps: sawsDeps}
	writeMod(t, a.data.Settings.OutputDir, saws.file(), saws, "Insane F")
	m := factorioMod{Name: "SpaceAgeWithoutSpace", Version: "0.0.12", Factorio: "2.0", Deps: []string{"space-age"}}
	mods := filepath.Join(ap, "factorio_saws", "mods")
	writeMod(t, mods, m.file(), m, "")
	os.WriteFile(filepath.Join(mods, "mod-settings.dat"), []byte("settings"), 0o644)
	a.apply(action{Do: "asyncServer", ID: "mw:99", Value: "archipelago.gg:5"})
	a.state()
	// Nothing to choose, so it doesn't ask.
	if err := a.launch("99/P1"); err != nil {
		t.Fatal(err)
	}
	if got := (*runs)[0].args; !reflect.DeepEqual(got, []string{"Factorio - Space Age Without Space Client", "--", "--connect", "archipelago://Insane%20F:None@archipelago.gg:5"}) {
		t.Fatal(got)
	}
	on := []string{"AP-99-P1-Insane F_0.9.5", "SpaceAgeWithoutSpace_0.0.12", "base", "elevated-rails", "quality", "recycler", "space-age"}
	folder := filepath.Join(ap, "factorio", "AP-99-P1-Insane_F")
	if got := enabled(folder); !reflect.DeepEqual(got, on) || !reflect.DeepEqual(enabled(mods), on) {
		t.Fatal(got)
	}
	if b, _ := os.ReadFile(filepath.Join(folder, "mod-settings.dat")); string(b) != "settings" {
		t.Error("the game needs the server's mod settings")
	}
	if _, auto, _ := a.connectText("99/P1"); !auto {
		t.Error("asked to paste the address")
	}
}

func TestFactorioVersionsMustMatch(t *testing.T) {
	a, ap, runs := newFactorio(t)
	slot := factorioMod{Name: "AP-99-P1-F", Version: "0.6.6", Factorio: "2.0", Deps: vanillaDeps}
	writeMod(t, a.data.Settings.OutputDir, slot.file(), slot, "F")
	a.state()
	writeFactorio(t, filepath.Join(ap, "Steam", "steamapps", "common", "Factorio"), "2.1.28")
	if err := a.launch("99/P1"); err == nil || !strings.Contains(err.Error(), "must match") {
		t.Fatal(err)
	}
	// Another copy can be played instead.
	exe := writeFactorio(t, filepath.Join(ap, "Factorio 2.0"), "2.0.77")
	a.apply(action{Do: "gameApp", Game: "Factorio", Value: exe})
	if got, args, v, err := a.factorioGame("Factorio", exe); got != exe || len(args) > 0 || v != "2.0.77" || err != nil {
		t.Fatal(got, args, v, err)
	}
	writeFactorio(t, filepath.Join(ap, "server"), "2.1.28")
	if err := a.launch("99/P1"); err == nil || !strings.Contains(err.Error(), "is for Factorio 2.0") || len(*runs) > 0 {
		t.Fatal(err)
	}
}

func TestFactorioKeepsHandSetMods(t *testing.T) {
	a, ap, _ := newFactorio(t)
	slot := factorioMod{Name: "AP-99-P1-F", Version: "0.6.6", Factorio: "2.0", Deps: vanillaDeps}
	writeMod(t, a.data.Settings.OutputDir, slot.file(), slot, "F")
	server := filepath.Join(ap, "factorio", "mods")
	writeMod(t, server, slot.file(), slot, "F")
	os.WriteFile(filepath.Join(server, "mod-list.json"), []byte(`{"mods":[{"name":"base","enabled":true},{"name":"quality","enabled":true}]}`), 0o644)
	a.state()
	f, err := a.factorioSlot("99/P1")
	if err != nil || !slices.Contains(f.choices(), modChoice{"quality", "Quality (part of Space Age)", true}) {
		t.Fatal(f, err)
	}
}

func TestFactorioServerFolder(t *testing.T) {
	_, ap, _ := newFactorio(t)
	launcher, sa := filepath.Join(ap, "ArchipelagoLauncher.exe"), factorioWorlds["Factorio: Space Age"]
	root := filepath.Join(ap, "factorio")
	writeFactorio(t, root, "2.1.28")
	cfg := func(system string) {
		os.WriteFile(filepath.Join(root, "config-path.cfg"), []byte("config-path=__PATH__executable__/../../config\nuse-system-read-write-data-directories="+system), 0o644)
	}
	// Without a setting, Archipelago looks in its own folder. The zip version keeps its files with the program.
	cfg("false")
	if _, dir, err := factorioServer(launcher, sa); err != nil || dir != root {
		t.Fatal(dir, err)
	}
	os.MkdirAll(filepath.Join(root, "config"), 0o755)
	os.WriteFile(filepath.Join(root, "config", "config.ini"), []byte("; version=1\n[path]\nwrite-data=__PATH__executable__/../../data2\n"), 0o644)
	if _, dir, err := factorioServer(launcher, sa); err != nil || dir != filepath.Join(root, "data2") {
		t.Fatal(dir, err)
	}
	// The installed version shares its files with the game, so the two can't run together.
	cfg("true")
	if _, _, err := factorioServer(launcher, sa); err == nil {
		t.Fatal("used the user's own Factorio folder")
	}
}

func TestHosting(t *testing.T) {
	real := serverLog("now", "AP_1_F_Save.zip")
	for log, want := range map[string]bool{real: true, serverLog("now", "Archipelago.zip"): false, strings.Split(real, "changing")[0]: false, "": false,
		strings.Replace(real, "--start-server", "--create", 1): false} {
		if hosting(log, "AP_1_F_Save.zip") != want {
			t.Errorf("%v for %q", !want, log)
		}
	}
	// Yesterday's log isn't mistaken for a new server's.
	factorioWait, factorioPoll = 20*time.Millisecond, time.Millisecond
	defer func() { factorioWait, factorioPoll = 5*time.Minute, time.Second }()
	file := filepath.Join(t.TempDir(), "log")
	os.WriteFile(file, []byte(real), 0o644)
	if waitForServer(file, real, "AP_1_F_Save.zip") == nil {
		t.Error("used an old log")
	}
}

func TestHostSetting(t *testing.T) {
	file := filepath.Join(t.TempDir(), "host.yaml")
	os.WriteFile(file, []byte("general_options:\r\n  executable: wrong\r\nfactorio_options:\r\n  # Path\r\n  executable: \"C:\\\\My Games\\\\factorio\"\r\n  filter: false\r\nother:\r\n  executable: C:\\x\r\nthird:\r\n  executable: 'it''s'\r\n"), 0o644)
	for section, want := range map[string]string{"factorio_options": `C:\My Games\factorio`, "other": `C:\x`, "third": "it's", "none": ""} {
		if got := hostSetting(file, section, "executable"); got != want {
			t.Errorf("%s: %q", section, got)
		}
	}
}

func TestSteamFactorioInAnotherLibrary(t *testing.T) {
	dir := t.TempDir()
	games := filepath.Join(dir, "Games")
	writeFactorio(t, filepath.Join(games, "steamapps", "common", "Factorio"), "2.0.77")
	os.MkdirAll(filepath.Join(dir, "steamapps"), 0o755)
	path, _ := json.Marshal(games)
	os.WriteFile(filepath.Join(dir, "steamapps", "libraryfolders.vdf"), []byte("\"libraryfolders\"\n{\n\t\"0\"\n\t{\n\t\t\"path\"\t\t"+string(path)+"\n\t}\n}\n"), 0o644)
	if got := steamFactorio(filepath.Join(dir, "steam.exe")); got != filepath.Join(games, "steamapps", "common", "Factorio") {
		t.Fatal(got)
	}
}

func TestFactorioNotesSurviveTheNewKey(t *testing.T) {
	a, _, _ := newFactorio(t)
	slot := factorioMod{Name: "AP-99-P1-F", Version: "0.6.6", Factorio: "2.0", Deps: vanillaDeps}
	writeMod(t, a.data.Settings.OutputDir, slot.file(), slot, "F")
	a.data.Slots["file:"+slot.file()] = &SlotMeta{Notes: "rail base"}
	if g := find(a.state(), "mw:99"); g == nil || g.Slots[0].Notes != "rail base" {
		t.Fatalf("%+v", g)
	}
}

func TestFactorioModComesFromTheRoom(t *testing.T) {
	a, ap, _ := newFactorio(t)
	slot := factorioMod{Name: "AP-99-P1-F", Version: "0.6.6", Factorio: "2.0", Deps: vanillaDeps}
	writeMod(t, ap, "x", slot, "F")
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	a.http = srv.Client()
	mux.HandleFunc("/api/room_status/"+room1, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"downloads":[{"slot":1,"download":"/dl"}]}`))
	})
	mux.HandleFunc("/dl", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", "attachment; filename="+slot.file())
		http.ServeFile(w, r, filepath.Join(ap, "x"))
	})
	a.data.Asyncs["mw:"+room1] = &Async{Room: srv.URL + "/room/" + room1}
	a.data.Imported[room1+"/P1"] = &ImportedSlot{Async: "mw:" + room1, Player: 1, Name: "F", Game: "Factorio"}
	a.state()
	if f, err := a.factorioSlot(room1 + "/P1"); err != nil || f.mod.Name != slot.Name {
		t.Fatal(err)
	}
	if g := find(a.state(), "mw:"+room1); len(g.Slots) != 1 || g.Slots[0].File == "" {
		t.Fatalf("%+v", g.Slots)
	}
}
