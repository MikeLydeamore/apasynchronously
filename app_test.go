package main

import (
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"archive/zip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const room1, room2 = "BPvTjFU-Tfax0TGcXiAsSQ", "a_b-c_d-e_f-g_h-i_j-k_"

func patch(t *testing.T, dir, file, game, name string, player int, server any) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, file))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z := zip.NewWriter(f)
	w, _ := z.Create("archipelago.json")
	json.NewEncoder(w).Encode(map[string]any{"game": game, "player": player, "player_name": name, "server": server})
	z.Close()
}

func newApp(t *testing.T) *App {
	dir := t.TempDir()
	data, err := loadData(filepath.Join(dir, "data.json"))
	if err != nil {
		t.Fatal(err)
	}
	data.Settings.OutputDir = filepath.Join(dir, "output")
	data.Settings.Launcher = filepath.Join(dir, "ArchipelagoLauncher.exe")
	os.Mkdir(data.Settings.OutputDir, 0o755)
	os.WriteFile(data.Settings.Launcher, nil, 0o755)
	return &App{data: data, dataPath: filepath.Join(dir, "data.json"), token: "tok", host: "127.0.0.1:1", waits: []time.Duration{0, 0, 0}, http: http.DefaultClient}
}

func find(v stateView, id string) *asyncView {
	for i := range v.Asyncs {
		if v.Asyncs[i].ID == id {
			return &v.Asyncs[i]
		}
	}
	return nil
}

func TestParseName(t *testing.T) {
	for file, want := range map[string]struct {
		mw     string
		player int
		name   string
	}{
		"P3_InsaneCrystal_" + room1 + ".apcrystal":     {room1, 3, "InsaneCrystal"},
		"P3_InsaneCrystal_" + room1 + " (1).apcrystal": {room1, 3, "InsaneCrystal"},
		"P12_Insane_FR_" + room2 + ".apfirered":        {room2, 12, "Insane_FR"},
		"AP_12345678901234567890_P4_InsaneFR.apx":      {"12345678901234567890", 4, "InsaneFR"},
		"AP_" + room1 + "_P7_InsaneOoT.apz5":           {room1, 7, "InsaneOoT"},
		"AP_" + room1 + "_SP.apzl":                     {room1, 0, ""},
		"InsaneCrystal.apcrystal":                      {"", 0, "InsaneCrystal"},
	} {
		mw, p, n := parseName(file)
		if mw != want.mw || p != want.player || n != want.name {
			t.Errorf("%s: got %q %d %q", file, mw, p, n)
		}
	}
}

func TestSameNameStaysSeparate(t *testing.T) {
	a := newApp(t)
	out := a.data.Settings.OutputDir
	patch(t, out, "P3_InsaneCrystal_"+room1+".apcrystal", "Pokemon Crystal", "InsaneCrystal", 3, "archipelago.gg:1111")
	patch(t, out, "P3_InsaneCrystal_"+room2+".apcrystal", "Pokemon Crystal", "InsaneCrystal", 3, nil)
	patch(t, out, "InsaneCrystal.apcrystal", "Pokemon Crystal", "InsaneCrystal", 3, "")
	os.WriteFile(filepath.Join(out, "P3_InsaneCrystal_"+room1+".gbc"), []byte("rom"), 0o644)
	os.WriteFile(filepath.Join(out, "AP_123.zip"), []byte("junk"), 0o644)

	if err := a.apply(action{Do: "asyncName", ID: "mw:" + room1, Value: "Crazy one"}); err != nil {
		t.Fatal(err)
	}
	if err := a.apply(action{Do: "slotDone", ID: room1 + "/P3", On: true}); err != nil {
		t.Fatal(err)
	}
	v := a.state()
	one, two, loose := find(v, "mw:"+room1), find(v, "mw:"+room2), find(v, unsorted)
	if one == nil || two == nil || loose == nil || len(v.Asyncs) != 3 {
		t.Fatalf("groups: %+v", v.Asyncs)
	}
	if one.Name != "Crazy one" || two.Name != "" || !one.Slots[0].Done || two.Slots[0].Done {
		t.Fatalf("metadata leaked between slots: %+v", v.Asyncs)
	}

	// Each button opens its own multiworld's patch.
	var opened string
	a.openPatch = func(_, p string) error { opened = p; return nil }
	for _, r := range []string{room1, room2} {
		if err := a.launch(r + "/P3"); err != nil || !strings.Contains(opened, r) {
			t.Fatalf("launched %q, %v", opened, err)
		}
	}

	// Moving a loose file and reloading from disk keeps everything.
	if err := a.apply(action{Do: "slotMove", ID: loose.Slots[0].Key, Async: "mw:" + room2}); err != nil {
		t.Fatal(err)
	}
	if a.data, _ = loadData(a.dataPath); a.data == nil {
		t.Fatal("reload failed")
	}
	v = a.state()
	if find(v, unsorted) != nil || len(find(v, "mw:"+room2).Slots) != 2 || find(v, "mw:"+room1).Name != "Crazy one" {
		t.Fatalf("after reload: %+v", v.Asyncs)
	}
}

func TestManualSlot(t *testing.T) {
	a := newApp(t)
	a.apply(action{Do: "asyncNew", Name: "PC games"})
	id := a.state().Asyncs[0].ID
	if err := a.apply(action{Do: "slotNew", Async: id, Name: "InsaneTunic", Game: "TUNIC"}); err != nil {
		t.Fatal(err)
	}
	key := a.state().Asyncs[0].Slots[0].Key
	if a.launch(key) == nil {
		t.Fatal("launched without a program")
	}
	a.apply(action{Do: "gameApp", Game: "TUNIC", Value: `"C:\Games\Tunic.exe"`})
	var opened string
	a.openApp = func(s string) error { opened = s; return nil }
	if err := a.launch(key); err != nil || opened != `C:\Games\Tunic.exe` {
		t.Fatal(opened, err)
	}
}

func TestRequestsNeedTokenAndHost(t *testing.T) {
	a := newApp(t)
	for _, c := range []struct {
		host, token string
		code        int
	}{{"127.0.0.1:1", "tok", 200}, {"127.0.0.1:1", "", 404}, {"evil.example", "tok", 404}} {
		r := httptest.NewRequest(http.MethodGet, "/api", nil)
		r.Host = c.host
		r.Header.Set("X-Token", c.token)
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%+v got %d", c, w.Code)
		}
	}
}

func TestCorruptDataIsNotReplaced(t *testing.T) {
	p := filepath.Join(t.TempDir(), "data.json")
	os.WriteFile(p, []byte("{broken"), 0o600)
	if _, err := loadData(p); err == nil {
		t.Fatal("expected an error")
	}
}

func TestCheeseImportAndPatchDownload(t *testing.T) {
	a := newApp(t)
	var patchBytes []byte
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	a.http, a.cheese = srv.Client(), srv.URL
	mux.HandleFunc("/api/tracker/"+room2, func(w http.ResponseWriter, r *http.Request) {
		game := func(pos int, name, game, by string) map[string]any {
			return map[string]any{"position": pos, "name": name, "game": game, "checks_done": 5, "checks_total": 9,
				"completion_status": "incomplete", "effective_discord_username": by, "last_activity": map[int]any{1: "2026-12-09T08:11:40.668543Z"}[pos]}
		}
		json.NewEncoder(w).Encode(map[string]any{"title": "Birthday", "room_link": srv.URL + "/room/" + room1,
			"room_host": "archipelago.gg", "last_port": 52405, "games": []any{
				game(1, "Totally/Different", "Pokemon Emerald", "InsaneAU"), game(2, "Balala", "Balatro", "insaneau"), game(3, "NotMine", "TUNIC", "other")}})
	})
	mux.HandleFunc("/api/room_status/"+room1, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"downloads":[{"slot":1,"download":"/dl_patch/x/1"}]}`))
	})
	mux.HandleFunc("/dl_patch/x/1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", "attachment; filename=P1_x.apemerald")
		w.Write(patchBytes)
	})
	tmp := t.TempDir()
	patch(t, tmp, "x", "Pokemon Emerald", "Totally/Different", 1, "archipelago.gg:1")
	patchBytes, _ = os.ReadFile(filepath.Join(tmp, "x"))

	imp := action{Do: "cheese", Value: "https://cheesetrackers.theincrediblewheelofchee.se/tracker/" + room2, Name: "insaneau"}
	if err := a.apply(imp); err != nil {
		t.Fatal(err)
	}
	g := find(a.state(), "mw:"+room1)
	if g == nil || g.Name != "Birthday" || len(g.Slots) != 2 || g.Slots[0].Total != 9 {
		t.Fatalf("%+v", g)
	}
	if g.Slots[0].Active != "2026-12-09T08:11:40.668543Z" || g.Slots[1].Active != "" {
		t.Fatalf("last activity: %+v", g.Slots)
	}
	if _, ok := a.launch(room1 + "/P2").(needApp); !ok {
		t.Fatal("a game without a patch should ask how it starts")
	}
	var opened string
	a.openPatch = func(_, p string) error { opened = p; return nil }
	if err := a.launch(room1 + "/P1"); err != nil || filepath.Dir(opened) != a.data.Settings.OutputDir {
		t.Fatal(opened, err)
	}
	a.apply(action{Do: "asyncName", ID: "mw:" + room1, Value: "Mine"})
	if err := a.apply(imp); err != nil {
		t.Fatal(err)
	}
	// The downloaded patch joins the imported slot, the new name survives, and the current port wins.
	g = find(a.state(), "mw:"+room1)
	if len(g.Slots) != 2 || g.Name != "Mine" || g.Slots[0].File == "" || g.Slots[0].Server != "archipelago.gg:52405" {
		t.Fatalf("%+v", g)
	}
}

func TestSavePatch(t *testing.T) {
	a := newApp(t)
	for i, want := range []string{"x.apemerald", "x (1).apemerald"} {
		p, err := savePatch(a.data.Settings.OutputDir, `..\..\x.apemerald`, strings.NewReader(strings.Repeat("a", i)))
		if err != nil || p != filepath.Join(a.data.Settings.OutputDir, want) {
			t.Fatal(p, err)
		}
	}
	for _, bad := range []string{"evil.exe", "multi.zip"} {
		if _, err := savePatch(a.data.Settings.OutputDir, bad, strings.NewReader("a")); err == nil {
			t.Error("accepted", bad)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(a.data.Settings.OutputDir, "*.tmp")); len(left) > 0 {
		t.Error("left", left)
	}
}

func TestZipIsNeverOpenedWithLauncher(t *testing.T) {
	a := newApp(t)
	patch(t, a.data.Settings.OutputDir, "AP_"+room1+"_P3_KH.zip", "Kingdom Hearts 2", "KH", 3, "")
	a.state()
	if _, ok := a.launch(room1 + "/P3").(needApp); !ok {
		t.Fatal("zip should ask how the game starts")
	}
}

func TestHostPatchLinksOnlyAfterConfirmation(t *testing.T) {
	a := newApp(t)
	out := a.data.Settings.OutputDir
	target := "mw:" + room1
	a.data.Asyncs[target] = &Async{Name: "Birthday", Tracker: room2}
	a.data.Imported[room1+"/P5"] = &ImportedSlot{Async: target, Player: 5, Name: "Some Name", Game: "Pokemon Crystal"}
	patch(t, out, "AP_111_P5_Some_Name.apcrystal", "Pokemon Crystal", "Some Name", 5, "")
	patch(t, out, "AP_222_P6_Some_Name.apcrystal", "Pokemon Crystal", "Some Name", 6, "")

	v := a.state()
	if g := find(v, "mw:111"); g == nil || g.Suggest != target || find(v, "mw:222").Suggest != "" || !find(v, target).Slots[0].ByApp {
		t.Fatalf("%+v", v.Asyncs)
	}
	if err := a.apply(action{Do: "asyncSame", ID: "mw:111", Async: target}); err != nil {
		t.Fatal(err)
	}
	v = a.state()
	if g := find(v, target); find(v, "mw:111") != nil || len(g.Slots) != 1 || g.Slots[0].ByApp || !g.Linked {
		t.Fatalf("%+v", v.Asyncs)
	}
	var opened string
	a.openPatch = func(_, p string) error { opened = p; return nil }
	if err := a.launch(room1 + "/P5"); err != nil || !strings.Contains(opened, "AP_111_") {
		t.Fatal(opened, err)
	}
	a.apply(action{Do: "asyncUnlink", ID: target})
	if find(a.state(), "mw:111") == nil {
		t.Fatal("unlink did not restore the group")
	}
}

func writePack(t *testing.T, dir, name, manifest string) {
	t.Helper()
	os.MkdirAll(filepath.Join(dir, name), 0o755)
	if err := os.WriteFile(filepath.Join(dir, name, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestListPacks(t *testing.T) {
	dir := t.TempDir()
	writePack(t, dir, "crystal", "\ufeff"+`{ // comment
		"name":"Crystal // AP", "game_name":"Pokémon Crystal", "package_uid":"crys", /* x */
		"variants":{"map":{"display_name":"Map","flags":["ap",]},"plain":{"display_name":"Plain","flags":[]},}, }`)
	writePack(t, dir, "tunic", `{"name":"Tunic","game_name":"TUNIC","package_uid":"tun"}`)
	os.WriteFile(filepath.Join(dir, "junk.zip"), []byte("x"), 0o644)
	got, likely := packsFor("Pokemon Crystal", listPacks([]string{dir, dir, "missing"}))
	if len(got) != 2 || likely != 1 || got[0].Pack != "crys" || got[0].Variant != "map" || got[0].Label != "Crystal // AP: Map" {
		t.Fatalf("%d %+v", likely, got)
	}
}

func TestPackVersions(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	pack := func(uid, version, variants string) string {
		return `{"name":"Crystal","game_name":"Pokemon Crystal","package_uid":"` + uid + `","package_version":` + version + `,"variants":{` + variants + `}}`
	}
	ap := `"map":{"display_name":"Map","flags":["ap"]}`
	writePack(t, dir, "a", pack("crys", `"1.9.0"`, ap))
	writePack(t, dir, "b", pack("crys", `"v1.10.0"`, ap))
	writePack(t, other, "copy", pack("crys", `"1.9.0"`, ap))
	writePack(t, dir, "unversioned", pack("crys", `7`, ap))
	writePack(t, dir, "fork", pack("fork", `"1.10.0"`, ap+`,"map2":{"display_name":"Map","flags":["ap"]}`))
	var got []string
	for _, o := range listPacks([]string{dir, other}) {
		got = append(got, o.Pack+"/"+o.Variant+"/"+o.Version+"/"+o.Label)
	}
	want := []string{
		"crys/map//Crystal: Map, v1.10.0 [crys, map]",
		"crys/map/1.9.0/Crystal: Map, v1.9.0 (older)",
		"fork/map//Crystal: Map, v1.10.0 [fork, map]",
		"fork/map2//Crystal: Map, v1.10.0 [fork, map2]",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s", strings.Join(got, "\n"))
	}
	order := []string{"", "0.9", "1.0.0-alpha", "1.0.0-beta+5", "1.0.0", "1.0.0.2", "1.0.0.10", "V1.0.1", "1.2", "1.10"}
	for i := range order {
		for j := range order {
			if versionLess(order[i], order[j]) != (i < j) {
				t.Errorf("%q < %q is wrong", order[i], order[j])
			}
		}
	}
}

func TestLaunchTracker(t *testing.T) {
	a := newApp(t)
	exe := filepath.Join(filepath.Dir(a.dataPath), "poptracker.exe")
	os.WriteFile(exe, nil, 0o755)
	var ran []string
	a.run = func(e string, args ...string) error { ran = append([]string{e}, args...); return nil }

	// A sleeping room whose port changes when it wakes.
	live, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	_, port, _ := net.SplitHostPort(live.Addr().String())
	awake := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/room_status/"+room1, func(w http.ResponseWriter, r *http.Request) {
		if awake {
			fmt.Fprintf(w, `{"last_port":%s,"last_activity":%q,"timeout":7200,"players":[["A","g"],["B","g"],["C","g"],["D","g"],["Real Name","g"]]}`, port, time.Now().UTC().Format(http.TimeFormat))
		} else {
			fmt.Fprintf(w, `{"last_port":1,"last_activity":%q,"timeout":7200}`, time.Now().Add(-3*time.Hour).UTC().Format(http.TimeFormat))
		}
	})
	mux.HandleFunc("/room/"+room1, func(w http.ResponseWriter, r *http.Request) { awake = true })
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	a.http = srv.Client()

	id := "mw:" + room1
	a.data.Asyncs[id] = &Async{Tracker: room2, Room: srv.URL + "/room/" + room1, Server: "127.0.0.1:1"}
	a.data.Imported[room1+"/P5"] = &ImportedSlot{Async: id, Player: 5, Name: "Alias (Real Name)", Game: "Pokemon Crystal"}
	a.state()

	if _, ok := a.launchTracker(room1 + "/P5").(needSetup); !ok {
		t.Fatal("should ask for a tracker first")
	}
	if a.apply(action{Do: "popTracker", Value: "/nowhere"}) == nil {
		t.Fatal("accepted a missing PopTracker")
	}
	a.apply(action{Do: "popTracker", Value: filepath.Dir(exe)}) // the folder is enough
	if err := a.apply(action{Do: "gameTracker", Game: "Pokemon Crystal", Pack: "crys", Variant: "map"}); err != nil {
		t.Fatal(err)
	}
	if err := a.launchTracker(room1 + "/P5"); err != nil {
		t.Fatal(err)
	}
	want := []string{exe, "--load-pack", "crys", "--pack-variant", "map", "--ap-host", "127.0.0.1:" + port, "--ap-slot", "Real Name"}
	if strings.Join(ran, "|") != strings.Join(want, "|") || a.data.Asyncs[id].Server != "127.0.0.1:"+port {
		t.Fatalf("%q", ran)
	}

	// An older version is only asked for when the user chose one.
	a.apply(action{Do: "gameTracker", Game: "Pokemon Crystal", Pack: "crys", Variant: "map", Version: "1.9.0"})
	if err := a.launchTracker(room1 + "/P5"); err != nil || !strings.Contains(strings.Join(ran, "|"), "|--pack-version|1.9.0|") {
		t.Fatalf("%v %q", err, ran)
	}
	a.apply(action{Do: "gameTracker", Game: "Pokemon Crystal", Pack: "crys", Variant: "map"})

	// Launching the game puts the new port in the patch, under the same filename so saves still match.
	old := filepath.Join(a.data.Settings.OutputDir, "P5_x_"+room1+".apcrystal")
	patch(t, filepath.Dir(old), filepath.Base(old), "Pokemon Crystal", "Real Name", 5, "127.0.0.1:1")
	a.state()
	var opened string
	a.openPatch = func(_, p string) error { opened = p; return nil }
	if err := a.launch(room1 + "/P5"); err != nil || opened != old || *readManifest(old).Server != "127.0.0.1:"+port {
		t.Fatal(opened, err)
	}

	// A patch generated locally has no server until the user gives one.
	patch(t, a.data.Settings.OutputDir, "AP_111_P5_Any.apcrystal", "Pokemon Crystal", "Any", 5, "")
	a.state()
	n, ok := a.launchTracker("111/P5").(needServer)
	if !ok || n.async != "mw:111" {
		t.Fatal("should ask for the server")
	}
	if a.apply(action{Do: "asyncServer", ID: n.async, Value: "nonsense"}) == nil {
		t.Fatal("accepted an address without a port")
	}
	a.apply(action{Do: "asyncServer", ID: n.async, Value: "localhost:38281"})
	if err := a.launchTracker("111/P5"); err != nil || ran[6] != "localhost:38281" {
		t.Fatal(ran, err)
	}
}

func TestSetPatchServerKeepsEverythingElse(t *testing.T) {
	file := filepath.Join(t.TempDir(), "p.apx")
	f, _ := os.Create(file)
	z := zip.NewWriter(f)
	w, _ := z.Create("delta.bsdiff4")
	w.Write([]byte("patch data"))
	w, _ = z.Create("archipelago.json")
	w.Write([]byte(`{"server":null,"player":3,"base_checksum":"abc","big":12345678901234567890,"procedure":[["x",["y"]]]}`))
	z.Close()
	f.Close()
	when := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	os.Chtimes(file, when, when)
	if err := setPatchServer(file, "archipelago.gg:5"); err != nil {
		t.Fatal(err)
	}
	r, err := zip.OpenReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	read := func(n string) string { f, _ := r.Open(n); b, _ := io.ReadAll(f); return string(b) }
	if len(r.File) != 2 || read("delta.bsdiff4") != "patch data" ||
		read("archipelago.json") != `{"base_checksum":"abc","big":12345678901234567890,"player":3,"procedure":[["x",["y"]]],"server":"archipelago.gg:5"}` {
		t.Fatal(read("archipelago.json"))
	}
	if st, _ := os.Stat(file); !st.ModTime().Equal(when) {
		t.Fatal("modified time changed")
	}
	bad := filepath.Join(t.TempDir(), "bad.apx")
	os.WriteFile(bad, []byte("not a zip"), 0o644)
	if b, _ := os.ReadFile(bad); setPatchServer(bad, "x:1") == nil || string(b) != "not a zip" {
		t.Fatal("damaged a file it couldn't read")
	}
}

func TestRoomIsAskedSparingly(t *testing.T) {
	a := newApp(t)
	var asked, opened atomic.Int32
	activity := time.Now().UTC()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/room_status/"+room1, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		// Port 1 never answers, so a waking room uses every check it is allowed.
		fmt.Fprintf(w, `{"last_port":1,"last_activity":%q,"timeout":7200}`, activity.Format(http.TimeFormat))
	})
	mux.HandleFunc("/room/"+room1, func(http.ResponseWriter, *http.Request) { opened.Add(1) })
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	a.http = srv.Client()
	link := srv.URL + "/room/" + room1

	launchAll := func() {
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); a.liveRoom(link) }()
		}
		wg.Wait()
	}
	launchAll()
	if asked.Load() != 1 || opened.Load() != 0 {
		t.Fatalf("awake: asked %d, opened %d", asked.Load(), opened.Load())
	}
	a.rooms, activity = nil, activity.Add(-3*time.Hour)
	asked.Store(0)
	launchAll()
	if asked.Load() != 4 || opened.Load() != 1 {
		t.Fatalf("asleep: asked %d, opened %d", asked.Load(), opened.Load())
	}
	a.rooms[link].fetched = time.Now().Add(-roomCacheTime)
	a.liveRoom(link)
	if asked.Load() == 4 {
		t.Fatal("an old answer was reused")
	}
	a.state()
	n := asked.Load()
	a.state()
	if asked.Load() != n {
		t.Fatal("refreshing the window contacted the room")
	}
}

func TestThemeIsInThePage(t *testing.T) {
	a := newApp(t)
	for value, want := range map[string]string{"dark": "dark", "light": "light", `"><script>`: ""} {
		if err := a.apply(action{Do: "theme", Value: value}); err != nil {
			t.Fatal(err)
		}
		d, err := loadData(a.dataPath)
		if err != nil || d.Settings.Theme != want {
			t.Errorf("%q was saved as %q, %v", value, d.Settings.Theme, err)
		}
		r := httptest.NewRequest(http.MethodGet, "/?t=tok", nil)
		r.Host = a.host
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		if !strings.Contains(w.Body.String(), `<html lang="en" data-theme="`+want+`">`) {
			t.Errorf("%q is missing from the page", want)
		}
	}
}

func TestStillBK(t *testing.T) {
	a := newApp(t)
	game := map[string]any{"id": 77, "position": 4, "name": "InsaneFR", "game": "Pokemon FireRed", "checks_done": 5, "checks_total": 9,
		"completion_status": "incomplete", "progression_status": "bk", "availability_status": "claimed", "discord_ping": "liberally",
		"notes": "old", "claimed_by_ct_user_id": 12, "effective_discord_username": "insaneau", "last_checked": "2026-12-16T11:18:19.382Z"}
	var puts []map[string]any
	var ifOwner string
	code := http.StatusOK
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tracker/"+room2, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"title": "Birthday", "games": []any{
			map[string]any{"id": 76, "position": 3, "name": "NotMine", "progression_status": "bk", "effective_discord_username": "other"}, game}})
	})
	mux.HandleFunc("PUT /api/tracker/"+room2+"/game/77", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		puts, ifOwner = append(puts, body), r.Header.Get("X-If-Owner-Is")
		w.WriteHeader(code)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	a.cheese = srv.URL
	if err := a.apply(action{Do: "cheese", Value: room2, Name: "InsaneAU"}); err != nil {
		t.Fatal(err)
	}
	key := "ct-" + room2 + "/P4"
	view := func() slotView { return find(a.state(), "mw:ct-"+room2).Slots[0] }
	if !view().StillBK {
		t.Fatal("a BK slot should offer Still BK")
	}

	// Changes made on the website since the import are kept.
	game["notes"], game["progression_status"] = "nëw", "soft_bk"
	start := time.Now().Add(-time.Second)
	if err := a.markBK(key, ""); err != nil {
		t.Fatal(err)
	}
	b := puts[0]
	if b["notes"] != "nëw" || b["progression_status"] != "soft_bk" || b["discord_ping"] != "liberally" || b["availability_status"] != "claimed" ||
		b["completion_status"] != "incomplete" || b["claimed_by_ct_user_id"] != 12.0 || ifOwner != `{"claimed_by_ct_user_id":12}` {
		t.Fatalf("sent %+v, owner %s", b, ifOwner)
	}
	if at, err := time.Parse(time.RFC3339, view().Checked); err != nil || at.Before(start) || b["last_checked"] != view().Checked {
		t.Fatalf("checked %q, sent %v", view().Checked, b["last_checked"])
	}

	// A refused update isn't shown as done.
	before := view().Checked
	code = http.StatusPreconditionFailed
	if a.markBK(key, "") == nil || view().Checked != before {
		t.Fatal("a refused update was treated as saved")
	}

	// Nothing is sent for a slot someone else has taken, or one that isn't BK now.
	puts, code = nil, http.StatusOK
	game["effective_discord_username"] = "other"
	if a.markBK(key, "") == nil {
		t.Fatal("updated someone else's slot")
	}
	game["effective_discord_username"], game["progression_status"] = "insaneau", "unblocked"
	if a.markBK(key, "") == nil || view().StillBK || len(puts) != 0 {
		t.Fatalf("a slot that isn't BK was updated: %+v", puts)
	}

	// Marking BK counts as a check and unblocking doesn't. Soft BK can be cleared too.
	if err := a.markBK(key, "bk"); err != nil || !view().StillBK || puts[0]["progression_status"] != "bk" || puts[0]["last_checked"] != view().Checked || view().Checked == game["last_checked"] {
		t.Fatalf("mark BK: %v %+v", err, puts)
	}
	game["progression_status"] = "soft_bk"
	if err := a.markBK(key, "unblocked"); err != nil || view().StillBK || !view().CanMark || puts[1]["progression_status"] != "unblocked" || puts[1]["last_checked"] != game["last_checked"] || puts[1]["notes"] != "nëw" {
		t.Fatalf("mark not BK: %v %+v", err, puts)
	}
	game["completion_status"] = "done"
	if a.markBK(key, "bk") == nil || a.markBK(key, "go") == nil || view().CanMark || len(puts) != 2 {
		t.Fatalf("a finished slot was updated: %+v", puts)
	}
	if got := asciiJSON([]byte(`"é😀"`)); got != `"\u00e9\ud83d\ude00"` {
		t.Fatal(got)
	}
}

func TestClientOpensBesideGame(t *testing.T) {
	a := newApp(t)
	var opened []string
	a.openApp = func(s string) error { opened = append(opened, s); return nil }
	a.run = func(exe string, args ...string) error {
		opened = append(opened, filepath.Base(exe)+" "+strings.Join(args, "|"))
		return nil
	}
	a.data.Asyncs["user:x"] = &Async{Name: "x", Server: "archipelago.gg:12345"}
	a.data.Manual["manual:kh"] = &ManualSlot{Async: "user:x", Name: "Insane KH", Game: "Kingdom Hearts 2"}
	check := func(want ...string) {
		t.Helper()
		opened = nil
		if err := a.launch("manual:kh"); err != nil || strings.Join(opened, ",") != strings.Join(want, ",") {
			t.Fatal(opened, err)
		}
	}
	set := func(client *string) {
		a.apply(action{Do: "gameApp", Game: "Kingdom Hearts 2", Value: "mods.exe", Client: client})
	}
	set(nil)
	check("mods.exe", "ArchipelagoLauncher.exe KH2 Client")
	own := `"C:\KH\client.exe"`
	set(&own)
	check("mods.exe", `C:\KH\client.exe`)

	// Turning the client off lasts after a restart.
	none := ""
	set(&none)
	var err error
	if a.data, err = loadData(a.dataPath); err != nil {
		t.Fatal(err)
	}
	check("mods.exe")

	if text, _, err := a.connectText("manual:kh"); err != nil || text != "Insane%20KH:None@archipelago.gg:12345" {
		t.Fatal(text, err)
	}

	// Without the Launcher, nothing half-opens.
	name := "KH2 Client"
	set(&name)
	os.Remove(a.data.Settings.Launcher)
	opened = nil
	if a.launch("manual:kh") == nil || opened != nil {
		t.Fatal("opened the game without its client", opened)
	}
}

func TestAutopelagoOpensEachSlot(t *testing.T) {
	a := newApp(t)
	var opened string
	a.openApp = func(s string) error { opened = s; return nil }
	add := func(async, name, server string) string {
		a.apply(action{Do: "asyncNew", Name: async})
		for _, g := range a.state().Asyncs {
			if g.Name != async {
				continue
			}
			if server != "" {
				a.apply(action{Do: "asyncServer", ID: g.ID, Value: server})
			}
			a.apply(action{Do: "slotNew", Async: g.ID, Name: name, Game: "Autopelago"})
			return find(a.state(), g.ID).Slots[0].Key
		}
		t.Fatal("no async")
		return ""
	}
	one, two := add("One", "InsaneRat", "archipelago.gg:1111"), add("Two", "Rat & Co+#1 é", "example.com:2222")
	check := func(key, want string) {
		t.Helper()
		opened = ""
		if err := a.launch(key); err != nil || opened != want {
			t.Fatalf("opened %q, %v\nwant   %q", opened, err, want)
		}
	}
	check(one, "https://autopelago.app/#/game?h=archipelago.gg&p=1111&s=InsaneRat")
	check(two, "https://autopelago.app/#/game?h=example.com&p=2222&s=Rat%20%26%20Co%2B%231%20%C3%A9")

	// The plain link that had to be entered before this was automatic.
	a.apply(action{Do: "gameApp", Game: "Autopelago", Value: "https://autopelago.app"})
	check(one, "https://autopelago.app#/game?h=archipelago.gg&p=1111&s=InsaneRat")

	// A link copied from Autopelago keeps its page and settings, but not its slot.
	a.apply(action{Do: "gameApp", Game: "Autopelago", Value: "https://autopelago.app/#/?h=old.example&p=9&s=Old&t=5&C=%23ff0000"})
	check(one, "https://autopelago.app/#/?C=%23ff0000&h=archipelago.gg&p=1111&s=InsaneRat&t=5")

	a.apply(action{Do: "gameApp", Game: "Autopelago", Value: `C:\Games\rat.lnk`})
	check(one, `C:\Games\rat.lnk`)

	a.apply(action{Do: "gameApp", Game: "Autopelago"})
	if _, ok := a.launch(add("Three", "InsaneRat", "")).(needServer); !ok {
		t.Fatal("didn't ask for the server")
	}
}

func TestClientOnlyGame(t *testing.T) {
	a := newApp(t)
	var ran string
	a.openApp = func(s string) error { t.Fatal("opened", s); return nil }
	a.run = func(exe string, args ...string) error { ran = strings.Join(args, "|"); return nil }
	a.data.Asyncs["user:x"] = &Async{Name: "x", Server: "archipelago.gg:12345"}
	a.data.Manual["manual:sc"] = &ManualSlot{Async: "user:x", Name: "Insane SC", Game: "Starcraft 2"}
	a.data.Manual["manual:kh"] = &ManualSlot{Async: "user:x", Name: "KH", Game: "Kingdom Hearts 2"}
	if err := a.launch("manual:sc"); err != nil || ran != "Starcraft 2 Client|archipelago://Insane%20SC:None@archipelago.gg:12345" {
		t.Fatal(ran, err)
	}
	if _, auto, err := a.connectText("manual:sc"); err != nil || !auto {
		t.Fatal("the client was given the address already", err)
	}

	// A client that is only filled in for the user doesn't replace choosing the game's program.
	if _, ok := a.launch("manual:kh").(needApp); !ok {
		t.Fatal("should ask for the program")
	}
	client := "KH2 Client"
	a.apply(action{Do: "gameApp", Game: "Kingdom Hearts 2", Client: &client})
	var err error
	if a.data, err = loadData(a.dataPath); err != nil {
		t.Fatal(err)
	}
	if err := a.launch("manual:kh"); err != nil || ran != "KH2 Client" {
		t.Fatal(ran, err)
	}
}

// These were checked against Archipelago's own CommonClient, which reads the names back unchanged.
func TestLoginEscapesNames(t *testing.T) {
	for name, want := range map[string]string{
		"InsaneBDSC2":         "InsaneBDSC2",
		"a@b:c/d?e#f%41+g[1]": "a%40b%3Ac%2Fd%3Fe%23f%2541%2Bg%5B1%5D",
		"Zoë星":                "Zo%C3%AB%E6%98%9F",
	} {
		if got := (&slotInfo{name: name, server: "archipelago.gg:1"}).login(); got != want+":None@archipelago.gg:1" {
			t.Error(got)
		}
	}
}

func TestRoomPassword(t *testing.T) {
	a := newApp(t)
	var ran []string
	var opened string
	a.openApp = func(s string) error { opened = s; return nil }
	a.run = func(exe string, args ...string) error { ran = args; return nil }
	a.data.Asyncs["user:x"] = &Async{Name: "x", Server: "archipelago.gg:12345"}
	for key, game := range map[string]string{"sc": "Starcraft 2", "kh": "Kingdom Hearts 2", "au": "Autopelago"} {
		a.data.Manual["manual:"+key] = &ManualSlot{Async: "user:x", Name: "Me", Game: game}
	}
	pop := filepath.Join(t.TempDir(), "poptracker.exe")
	os.WriteFile(pop, nil, 0o755)
	a.data.Settings.PopTracker = pop
	a.data.Settings.Trackers["Starcraft 2"] = &GameTracker{Pack: "sc2"}

	if err := a.apply(action{Do: "asyncPassword", ID: "user:x", Value: " p@s:s w/1 "}); err != nil {
		t.Fatal(err)
	}
	var err error
	if a.data, err = loadData(a.dataPath); err != nil {
		t.Fatal(err)
	}
	if err := a.launch("manual:sc"); err != nil || ran[1] != "archipelago://Me:p%40s%3As%20w%2F1@archipelago.gg:12345" {
		t.Fatal(ran, err)
	}
	if text, _, err := a.connectText("manual:kh"); err != nil || text != "Me:p%40s%3As%20w%2F1@archipelago.gg:12345" {
		t.Fatal(text, err)
	}
	if err := a.launchTracker("manual:sc"); err != nil || strings.Join(ran[len(ran)-2:], "|") != "--ap-password|p@s:s w/1" {
		t.Fatal(ran, err)
	}
	// A password Autopelago encrypted earlier would otherwise still be in a copied link.
	a.data.Settings.GameApps["Autopelago"] = "https://autopelago.app/#/game?W=old"
	if err := a.launch("manual:au"); err != nil || opened != "https://autopelago.app/#/game?h=archipelago.gg&p=12345&s=Me&w=p%40s%3As%20w%2F1" {
		t.Fatal(opened, err)
	}
}
