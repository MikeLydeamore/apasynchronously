// APAsynchronously: one place to organise and start Archipelago async slots.
package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func start(dir, name string, args ...string) error {
	c := exec.Command(name, args...)
	c.Dir = dir
	if err := c.Start(); err != nil {
		return err
	}
	go c.Wait()
	return nil
}

// openPatch is the equivalent of "Open Patch" in the Archipelago Launcher.
func openPatch(launcher, patch string) error {
	return start(filepath.Dir(launcher), launcher, patch)
}

// openApp opens a program, shortcut or URL such as steam://rungameid/123.
func openApp(target string) error {
	dir := ""
	if !strings.Contains(target, "://") {
		if _, err := os.Stat(target); err != nil {
			return err
		}
		dir = filepath.Dir(target)
	}
	if runtime.GOOS == "windows" {
		return start(dir, "rundll32", "url.dll,FileProtocolHandler", target)
	}
	return start(dir, "xdg-open", target)
}

func openWindow(url string) {
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles"} {
		edge := filepath.Join(os.Getenv(env), "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(edge); err == nil && start("", edge, "--app="+url, "--window-size=1100,800") == nil {
			return
		}
	}
	if err := openApp(url); err != nil {
		fmt.Println("Open this address in your browser:", url)
	}
}

func defaults(s *Settings) {
	if s.OutputDir != "" || s.Launcher != "" {
		return
	}
	root := filepath.Join(os.Getenv("ProgramData"), "Archipelago")
	s.OutputDir = filepath.Join(root, "output")
	s.Launcher = filepath.Join(root, "ArchipelagoLauncher.exe")
}

func fail(dir string, err error) {
	os.MkdirAll(dir, 0o755)
	log := filepath.Join(dir, "error.txt")
	os.WriteFile(log, []byte(err.Error()+"\n"), 0o600)
	openApp(log)
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

func main() {
	conf, err := os.UserConfigDir()
	if err != nil {
		conf = "."
	}
	dir := filepath.Join(conf, "APAsynchronously")
	running := filepath.Join(dir, "running.txt")

	// After an update, this copy takes over the address of the one that started it.
	updated := len(os.Args) > 1 && os.Args[1] == "--updated"
	addr, token := "127.0.0.1:0", randomID()
	if b, err := os.ReadFile(running); err == nil && updated {
		if u, err := url.Parse(string(b)); err == nil {
			addr, token = u.Host, u.Query().Get("t")
		}
	} else if err == nil {
		// A second start opens a window on the copy that is already running.
		client := http.Client{Timeout: time.Second}
		if r, err := client.Get(string(b)); err == nil {
			r.Body.Close()
			if r.StatusCode == 200 {
				openWindow(string(b))
				return
			}
		}
	}

	path := filepath.Join(dir, "data.json")
	data, err := loadData(path)
	if err != nil {
		fail(dir, fmt.Errorf("APAsynchronously could not read %s: %w", path, err))
	}
	defaults(&data.Settings)
	if _, err := os.Stat(data.Settings.PopTracker); err != nil {
		data.Settings.PopTracker = findPopTracker()
	}

	ln, err := listen(addr)
	if err != nil {
		fail(dir, err)
	}
	app := &App{data: data, dataPath: path, token: token, host: ln.Addr().String(),
		openPatch: openPatch, openApp: openApp,
		http: &http.Client{Timeout: 60 * time.Second}, cheese: cheeseURL, waits: wakeWaits,
		run: func(exe string, args ...string) error { return start(filepath.Dir(exe), exe, args...) }, lastSeen: time.Now().Add(time.Minute),
		exe: programPath(), restart: make(chan struct{}, 1), steam: findSteam, rcon: factorioRCON}
	address := "http://" + app.host + "/?t=" + app.token
	os.MkdirAll(dir, 0o755)
	os.WriteFile(running, []byte(address), 0o600)
	go removeOld(app.exe)

	srv := app.serve(ln)
	if os.Getenv("APASYNC_NO_WINDOW") == "" && !updated {
		openWindow(address)
	}
	for !app.idle(15 * time.Second) {
		select {
		case <-app.restart:
			if app.handOver(srv, address) {
				return
			}
			if ln, err = listen(app.host); err != nil {
				os.Remove(running)
				fail(dir, err)
			}
			srv = app.serve(ln)
		case <-time.After(time.Second):
		}
	}
	os.Remove(running)
}
