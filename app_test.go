package main

import (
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
	return &App{data: data, dataPath: filepath.Join(dir, "data.json"), token: "tok", host: "127.0.0.1:1", http: http.DefaultClient}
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
		if err := a.apply(action{Do: "launch", ID: r + "/P3"}); err != nil || !strings.Contains(opened, r) {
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
	if a.apply(action{Do: "launch", ID: key}) == nil {
		t.Fatal("launched without a program")
	}
	a.apply(action{Do: "gameApp", Game: "TUNIC", Value: `"C:\Games\Tunic.exe"`})
	var opened string
	a.openApp = func(s string) error { opened = s; return nil }
	if err := a.apply(action{Do: "launch", ID: key}); err != nil || opened != `C:\Games\Tunic.exe` {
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
				"completion_status": "incomplete", "effective_discord_username": by}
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
	if _, ok := a.apply(action{Do: "launch", ID: room1 + "/P2"}).(needApp); !ok {
		t.Fatal("a game without a patch should ask how it starts")
	}
	var opened string
	a.openPatch = func(_, p string) error { opened = p; return nil }
	if err := a.apply(action{Do: "launch", ID: room1 + "/P1"}); err != nil || filepath.Dir(opened) != a.data.Settings.OutputDir {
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
		p, err := a.savePatch(`..\..\x.apemerald`, strings.NewReader(strings.Repeat("a", i)))
		if err != nil || p != filepath.Join(a.data.Settings.OutputDir, want) {
			t.Fatal(p, err)
		}
	}
	for _, bad := range []string{"evil.exe", "multi.zip"} {
		if _, err := a.savePatch(bad, strings.NewReader("a")); err == nil {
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
	if _, ok := a.apply(action{Do: "launch", ID: room1 + "/P3"}).(needApp); !ok {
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
	if err := a.apply(action{Do: "launch", ID: room1 + "/P5"}); err != nil || !strings.Contains(opened, "AP_111_") {
		t.Fatal(opened, err)
	}
	a.apply(action{Do: "asyncUnlink", ID: target})
	if find(a.state(), "mw:111") == nil {
		t.Fatal("unlink did not restore the group")
	}
}
