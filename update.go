package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Set when building. version is the release's tag, or empty for a build that isn't a release.
var (
	version  string
	releases = "https://api.github.com/repos/MikeLydeamore/apasynchronously/releases/latest"
)

// UpdateCheck remembers what GitHub said, so restarting the app doesn't ask again.
type UpdateCheck struct {
	Next   time.Time `json:"next"`   // no automatic check before this
	Latest string    `json:"latest"` // newest release that can be installed
}

type release struct {
	Tag    string `json:"tag_name"`
	Assets []struct {
		Name   string `json:"name"`
		URL    string `json:"browser_download_url"`
		Digest string `json:"digest"`
	} `json:"assets"`
}

var reVersion = regexp.MustCompile(`^v(\d+)(?:\.(\d+))?(?:\.(\d+))?(-.+)?$`)

// newer reports whether tag is a full release that is newer than current.
func newer(tag, current string) bool {
	parse := func(s string) (n [4]int, ok bool) {
		m := reVersion.FindStringSubmatch(s)
		if m == nil {
			return n, false
		}
		for i := range 3 {
			n[i], _ = strconv.Atoi(m[i+1])
		}
		if m[4] == "" {
			n[3] = 1 // v1.2.0 comes after v1.2.0-beta
		}
		return n, true
	}
	t, ok := parse(tag)
	if !ok || t[3] == 0 {
		return false
	}
	c, ok := parse(current)
	if !ok {
		return true
	}
	for i := range t {
		if t[i] != c[i] {
			return t[i] > c[i]
		}
	}
	return false
}

// checkDue is true once a day. Builds that aren't releases only check when asked.
func (a *App) checkDue() bool { return version != "" && time.Now().After(a.data.Update.Next) }

func (a *App) checkUpdate(asked bool) error {
	a.updating.Lock()
	defer a.updating.Unlock()
	a.mu.Lock()
	due := a.checkDue()
	a.mu.Unlock()
	if !asked && !due {
		return nil
	}
	var r release
	err := a.getJSON(releases, &r)
	next, latest := 24*time.Hour, r.Tag
	if err != nil {
		next = time.Hour
	} else if newer(r.Tag, version) && r.zip() < 0 {
		// The zip is added a few minutes after the release is published.
		next, latest = 10*time.Minute, ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.data.Update.Next = time.Now().Add(next)
	if err == nil {
		a.data.Update.Latest = latest
	}
	if serr := a.data.save(a.dataPath); serr != nil {
		return serr
	}
	if err != nil {
		return fmt.Errorf("Couldn't check for updates: %w", err)
	}
	if latest == "" {
		return fmt.Errorf("%s is out, but its download isn't ready. Try again in a few minutes.", r.Tag)
	}
	return nil
}

func (r *release) zip() int {
	for i, f := range r.Assets {
		if f.Name == "APAsynchronously-"+r.Tag+".zip" {
			return i
		}
	}
	return -1
}

// installUpdate puts the newest release in place of the running program. Windows allows a running
// program to be renamed but not overwritten, so the old one is kept beside it until the new one runs.
func (a *App) installUpdate() error {
	a.updating.Lock()
	defer a.updating.Unlock()
	if len(a.restart) > 0 {
		return nil // already installed by another window
	}
	var r release
	if err := a.getJSON(releases, &r); err != nil {
		return fmt.Errorf("Couldn't download the update: %w", err)
	}
	i := r.zip()
	if i < 0 || !newer(r.Tag, version) {
		return errors.New("That update isn't available any more. Try again in a few minutes.")
	}
	program, err := a.download(r.Assets[i].URL, r.Assets[i].Digest)
	if err != nil {
		return fmt.Errorf("Couldn't download the update: %w", err)
	}
	if err := os.WriteFile(a.exe+".new", program, 0o755); err != nil {
		os.Remove(a.exe + ".new")
		return fmt.Errorf("Couldn't write to the app's folder, so nothing has changed: %w", err)
	}
	a.mu.Lock() // the app can't quit halfway through the swap
	defer a.mu.Unlock()
	os.Remove(a.exe + ".old")
	if err := rename(a.exe, a.exe+".old"); err != nil {
		os.Remove(a.exe + ".new")
		return fmt.Errorf("Couldn't replace the app, so nothing has changed: %w", err)
	}
	if err := rename(a.exe+".new", a.exe); err != nil {
		return errors.Join(fmt.Errorf("Couldn't replace the app: %w", err), rename(a.exe+".old", a.exe))
	}
	a.restart <- struct{}{}
	return nil
}

func (a *App) download(url, digest string) ([]byte, error) {
	client := *a.http
	client.Timeout = 5 * time.Minute
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", resp.Request.URL.Host, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 100<<20))
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(b); !strings.EqualFold(digest, "sha256:"+hex.EncodeToString(sum[:])) {
		return nil, errors.New("the file doesn't match the one on GitHub")
	}
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, err
	}
	f, err := z.Open("APAsynchronously.exe")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// rename retries for a moment, because virus scanners briefly lock new programs.
func rename(from, to string) (err error) {
	for range 20 {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

// serve answers the window until the returned server is shut down.
func (a *App) serve(ln net.Listener) *http.Server {
	quit := make(chan struct{})
	a.mu.Lock()
	a.quit = quit
	a.mu.Unlock()
	srv := &http.Server{Handler: a.handler()}
	srv.RegisterOnShutdown(func() { close(quit) })
	go srv.Serve(ln)
	return srv
}

// handOver starts the updated program on the same address, so the open window carries on with it.
// If that doesn't work, it puts the old program back and returns false.
func (a *App) handOver(srv *http.Server, url string) bool {
	// Let anything in progress finish first, such as a launch that is waking its room.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	srv.Close()

	cmd := exec.Command(a.exe, "--updated")
	cmd.Dir = filepath.Dir(a.exe)
	if cmd.Start() == nil {
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		if answers(url, done) {
			return true
		}
		cmd.Process.Kill()
		<-done
	}
	if rename(a.exe, a.exe+".new") == nil {
		rename(a.exe+".old", a.exe)
		os.Remove(a.exe + ".new")
	}
	return false
}

func answers(url string, stopped <-chan struct{}) bool {
	client := http.Client{Timeout: time.Second}
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); {
		if r, err := client.Get(url); err == nil {
			r.Body.Close()
			if r.StatusCode == http.StatusOK {
				return true
			}
		}
		select {
		case <-stopped:
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return false
}

// listen waits a moment for the address if the program that had it is still letting go.
func listen(addr string) (ln net.Listener, err error) {
	for range 50 {
		if ln, err = net.Listen("tcp", addr); err == nil {
			return ln, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, err
}

// removeOld deletes the previous version, which Windows allows once it has stopped running.
func removeOld(exe string) {
	os.Remove(exe + ".new")
	for range 30 {
		if _, err := os.Stat(exe + ".old"); err != nil {
			return
		}
		time.Sleep(time.Second)
		os.Remove(exe + ".old")
	}
}

// programPath is the file to replace when updating.
func programPath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		return real
	}
	return exe
}
