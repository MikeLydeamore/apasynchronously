package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// needApp tells the window to ask how a game starts.
type needApp struct{ game string }

func (e needApp) Error() string { return "Choose how to start " + e.game + " first." }

// launch starts a slot's game. It takes the lock itself, as waking a room can take a while.
func (a *App) launch(key string) error {
	a.mu.Lock()
	s, err := a.find(key)
	launcher, dir := a.data.Settings.Launcher, a.data.Settings.OutputDir
	target := a.data.Settings.GameApps[s.game]
	a.mu.Unlock()
	if err != nil {
		return err
	}
	file := s.file
	if !isPatchExt(strings.ToLower(filepath.Ext(file))) {
		if target != "" {
			return a.openApp(target)
		}
		if file != "" || s.room == "" {
			return needApp{s.game} // a mod zip, which the Launcher would try to host as a multiworld
		}
		file = ""
	}
	if st, err := os.Stat(launcher); err != nil || st.IsDir() {
		return errors.New("Archipelago Launcher wasn't found. Set its location in Settings.")
	}
	if file == "" {
		if file, err = a.fetchPatch(dir, s); errors.Is(err, errNoPatch) {
			return needApp{s.game}
		} else if err != nil {
			return fmt.Errorf("Couldn't download the patch: %w", err)
		}
	}
	if _, err := os.Stat(file); err != nil {
		return fmt.Errorf("Can't open the patch: %w", err)
	}
	// Clients connect to the address stored in the patch, which goes stale when a room changes port.
	// If it can't be refreshed, the game is still worth opening.
	a.refresh(s)
	if s.server != "" {
		if err := setPatchServer(file, s.server); err != nil {
			fmt.Fprintln(os.Stderr, "keeping the patch's old address:", err)
		}
	}
	return a.openPatch(launcher, file)
}

// setPatchServer changes the server address in a patch and nothing else. The file keeps its name
// and place because emulators name saves after the ROM, which is named after the patch.
func setPatchServer(file, server string) error {
	st, err := os.Stat(file)
	if err != nil {
		return err
	}
	old, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	z, err := zip.NewReader(bytes.NewReader(old), int64(len(old)))
	if err != nil {
		return err
	}
	var out bytes.Buffer
	w, found := zip.NewWriter(&out), false
	for _, f := range z.File {
		if found || !strings.HasSuffix(f.Name, "archipelago.json") {
			if err := w.Copy(f); err != nil {
				return err
			}
			continue
		}
		found = true
		r, err := f.Open()
		if err != nil {
			return err
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			return err
		}
		m := map[string]json.RawMessage{}
		if err := json.Unmarshal(b, &m); err != nil {
			return err
		}
		addr, _ := json.Marshal(server)
		if bytes.Equal(m["server"], addr) {
			return nil
		}
		m["server"] = addr
		if b, err = json.Marshal(m); err != nil {
			return err
		}
		e, err := w.CreateHeader(&zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: f.Modified})
		if err != nil {
			return err
		}
		if _, err := e.Write(b); err != nil {
			return err
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	if !found {
		return errors.New("the patch has no archipelago.json")
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), "update-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(out.Bytes())
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	os.Chmod(tmp.Name(), st.Mode())
	os.Chtimes(tmp.Name(), st.ModTime(), st.ModTime())
	return os.Rename(tmp.Name(), file)
}
