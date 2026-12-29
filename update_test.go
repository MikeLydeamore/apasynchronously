package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		tag, current string
		want         bool
	}{
		{"v1.0.1", "v1.0.0", true}, {"v1.10.0", "v1.9.0", true}, {"v2", "v1.9.9", true}, {"v1.0.0", "", true},
		{"v1.0.0", "v1.0.0-beta", true}, {"v1.0", "v1.0.0", false}, {"v1.0.0", "v1.0.1", false},
		{"v1.1.0-beta", "v1.0.0", false}, {"nightly", "v1.0.0", false}, {"", "", false},
	} {
		if got := newer(c.tag, c.current); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.tag, c.current, got)
		}
	}
}

// fakeGitHub publishes program as release tag. A nil program is a release whose zip isn't ready.
type fakeGitHub struct {
	*httptest.Server
	tag     string
	program []byte
	digest  string // overrides the real one
	checks  atomic.Int32
}

func newGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		f, _ := z.Create("APAsynchronously.exe")
		f.Write(g.program)
		z.Close()
		if r.URL.Path == "/zip" {
			w.Write(b.Bytes())
			return
		}
		g.checks.Add(1)
		assets := []map[string]string{}
		if g.program != nil {
			digest := g.digest
			if digest == "" {
				digest = fmt.Sprintf("sha256:%x", sha256.Sum256(b.Bytes()))
			}
			assets = append(assets, map[string]string{"name": "APAsynchronously-" + g.tag + ".zip", "browser_download_url": g.URL + "/zip", "digest": digest})
		}
		json.NewEncoder(w).Encode(map[string]any{"tag_name": g.tag, "assets": assets})
	}))
	t.Cleanup(g.Close)
	return g
}

func setVersion(t *testing.T, v, url string) {
	oldV, oldR := version, releases
	version, releases = v, url
	t.Cleanup(func() { version, releases = oldV, oldR })
}

func TestUpdateCheckIsDaily(t *testing.T) {
	g := newGitHub(t)
	g.tag, g.program = "v1.1.0", []byte("new")
	setVersion(t, "v1.0.0", g.URL)
	a := newApp(t)
	for range 3 {
		if err := a.checkUpdate(false); err != nil {
			t.Fatal(err)
		}
	}
	if n := g.checks.Load(); n != 1 {
		t.Errorf("asked GitHub %d times", n)
	}
	if v := a.state(); v.Update != "v1.1.0" || v.CheckDue {
		t.Errorf("update %q, due %v", v.Update, v.CheckDue)
	}
	version = "v1.1.0"
	if v := a.state(); v.Update != "" {
		t.Errorf("still offers %q after installing it", v.Update)
	}

	// A release is not offered until its zip has been built.
	g.tag, g.program = "v1.2.0", nil
	if err := a.checkUpdate(true); err == nil || a.state().Update != "" {
		t.Errorf("offered a release without a download: %v", err)
	}
	if wait := time.Until(a.data.Update.Next); wait > time.Hour {
		t.Errorf("waits %v for the download", wait)
	}

	// Test builds never ask by themselves.
	version = ""
	a.data.Update.Next = time.Time{}
	before := g.checks.Load()
	if a.checkUpdate(false); g.checks.Load() != before {
		t.Error("a test build checked by itself")
	}
}

func TestDamagedDownloadChangesNothing(t *testing.T) {
	g := newGitHub(t)
	g.tag, g.program, g.digest = "v1.1.0", []byte("new"), "sha256:00"
	setVersion(t, "v1.0.0", g.URL)
	a := newApp(t)
	a.exe, a.restart = filepath.Join(t.TempDir(), "app.exe"), make(chan struct{}, 1)
	os.WriteFile(a.exe, []byte("old"), 0o755)
	if err := a.installUpdate(); err == nil {
		t.Error("installed a damaged download")
	}
	files, _ := filepath.Glob(a.exe + "*")
	if b, _ := os.ReadFile(a.exe); string(b) != "old" || len(files) != 1 || len(a.restart) != 0 {
		t.Errorf("left %q in %v", b, files)
	}
}

// TestUpdateRunningApp updates a real copy of the app, first to a version that can't start.
func TestUpdateRunningApp(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	g := newGitHub(t)
	dir := t.TempDir()
	build := func(v string) string {
		out := filepath.Join(dir, v+".exe")
		if b, err := exec.Command("go", "build", "-ldflags", "-X main.version="+v+" -X main.releases="+g.URL, "-o", out, ".").CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, b)
		}
		return out
	}
	next, err := os.ReadFile(build("v1.1.0"))
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "My copy.exe") // people rename and move it
	if err := os.Rename(build("v1.0.0"), exe); err != nil {
		t.Fatal(err)
	}

	conf := filepath.Join(dir, "conf")
	running := filepath.Join(conf, "APAsynchronously", "running.txt")
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "APPDATA="+conf, "XDG_CONFIG_HOME="+conf, "HOME="+conf, "APASYNC_NO_WINDOW=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()

	url := ""
	call := func(body string) (v stateView, err error) {
		addr, token, _ := strings.Cut(url, "/?t=")
		req, _ := http.NewRequest("POST", addr+"/api", strings.NewReader(body))
		req.Header.Set("X-Token", token)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			return v, err
		}
		defer r.Body.Close()
		if r.StatusCode != 200 {
			return v, fmt.Errorf("%s", r.Status)
		}
		return v, json.NewDecoder(r.Body).Decode(&v)
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(40 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("timed out waiting for ", what)
			}
		}
	}
	const check = `{"do":"checkUpdate"}`
	wait("the app", func() bool {
		b, _ := os.ReadFile(running)
		url = string(b)
		_, err := call(check)
		return url != "" && err == nil
	})
	t.Cleanup(func() { cmd.Process.Kill() })

	// A new version that can't run: the old one comes back on the same address.
	g.tag, g.program = "v1.1.0", []byte("not a program")
	if _, err := call(`{"do":"update"}`); err != nil {
		t.Fatal(err)
	}
	wait("the old version to come back", func() bool {
		_, err := os.Stat(exe + ".old")
		v, cerr := call(check)
		return os.IsNotExist(err) && cerr == nil && v.Version == "v1.0.0"
	})

	// A good one takes over the same address, and the old one quits and is deleted.
	g.program = next
	if v, err := call(`{"do":"checkUpdate","on":true}`); err != nil || v.Update != "v1.1.0" {
		t.Fatalf("offered %q: %v", v.Update, err)
	}
	if _, err := call(`{"do":"update"}`); err != nil {
		t.Fatal(err)
	}
	wait("the new version", func() bool { v, err := call(check); return err == nil && v.Version == "v1.1.0" && v.Update == "" })
	<-exited
	wait("the old version to be deleted", func() bool { _, err := os.Stat(exe + ".old"); return os.IsNotExist(err) })
	if b, _ := os.ReadFile(running); string(b) != url {
		t.Error("a second start would no longer find the running app")
	}
	// Close its last window so that it quits. Windows can't delete the test's folder until then.
	r, err := http.Get(strings.Replace(url, "/?t=", "/alive?t=", 1))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if _, err := os.Stat(running); err != nil {
			time.Sleep(time.Second)
			return
		}
	}
	t.Error("the updated app never quit")
}
