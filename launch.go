package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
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
	target, chosen := a.data.Settings.GameApps[s.game]
	client := a.data.Settings.GameClients[s.game]
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if _, ok := factorioWorlds[s.game]; ok {
		return a.launchFactorio(key)
	}
	file := s.file
	if !isPatchExt(strings.ToLower(filepath.Ext(file))) {
		if s.game == autopelago && (target == "" || isWebLink(target)) {
			if err := a.locate(s); err != nil {
				return err
			}
			link, err := autopelagoLink(target, s.server, s.name, s.password)
			if err != nil {
				return err
			}
			return a.openWithClient(s, launcher, link, client)
		}
		if target != "" || chosen && client != "" {
			return a.openWithClient(s, launcher, target, client)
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

// Autopelago is a web page that reads the slot to play from its own address.
const autopelago, autopelagoURL = "Autopelago", "https://autopelago.app/"

func isWebLink(s string) bool {
	s = strings.ToLower(s)
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// autopelagoLink is the address that opens Autopelago connected to a slot. base is the link the user
// chose, if any. One copied from Autopelago while it is set up also holds the page, speed, colours
// and so on, which are kept. A plain link goes straight to the game.
func autopelagoLink(base, server, slot, password string) (string, error) {
	if base == "" {
		base = autopelagoURL
	}
	host, port, err := net.SplitHostPort(server)
	if err != nil {
		return "", fmt.Errorf("Can't read the server address %q.", server)
	}
	site, fragment, _ := strings.Cut(base, "#")
	page, query, copied := strings.Cut(fragment, "?")
	if !copied {
		page = "/game"
	}
	v, err := url.ParseQuery(query)
	if err != nil {
		return "", errors.New("The link saved for Autopelago isn't valid. Choose More, then Change game.")
	}
	v.Set("h", host)
	v.Set("p", port)
	v.Set("s", slot)
	if password != "" {
		v.Del("W") // one that Autopelago encrypted
		v.Set("w", password)
	}
	return site + "#" + page + "?" + strings.ReplaceAll(v.Encode(), "+", "%20"), nil
}

// openWithClient opens a game's program, if it has one, and then its client, if it has one. The client is a name
// from the Archipelago Launcher, such as "KH2 Client", or a program, shortcut or URL.
func (a *App) openWithClient(s *slotInfo, launcher, target, client string) error {
	byName := client != "" && !strings.ContainsAny(client, `/\`)
	if st, err := os.Stat(launcher); byName && (err != nil || st.IsDir()) {
		return errors.New("Archipelago Launcher wasn't found, so " + client + " can't start. Set its location in Settings.")
	}
	if target != "" {
		if err := a.openApp(target); err != nil {
			return err
		}
	}
	if client == "" {
		return nil
	}
	var err error
	if byName {
		args := []string{client}
		if linkClients[client] {
			a.refresh(s) // without an address the client still opens, and asks for one
			if s.server != "" {
				args = append(args, "archipelago://"+s.login())
			}
		}
		err = a.run(launcher, args...)
	} else {
		err = a.openApp(client)
	}
	if err != nil && target == "" {
		return fmt.Errorf("%s didn't open: %w", client, err)
	}
	if err != nil {
		return fmt.Errorf("The game opened, but %s didn't: %w", client, err)
	}
	return nil
}

// login is the slot name and address in the form that every client's server box accepts.
// They refuse a slot name without a password, so a room without one gets the same stand-in as the
// links on Archipelago's room pages. The KH2 Client can't recover from a wrong password.
func (s *slotInfo) login() string {
	password := s.password
	if password == "" {
		password = "None"
	}
	escape := func(t string) string { return strings.ReplaceAll(url.QueryEscape(t), "+", "%20") }
	return escape(s.name) + ":" + escape(password) + "@" + s.server
}

// connectText is what to paste into a client's server box, for clients that can't be given an
// address when they start. It is empty if no server is known. auto means the client has it already.
func (a *App) connectText(key string) (text string, auto bool, err error) {
	a.mu.Lock()
	s, err := a.find(key)
	auto = linkClients[a.data.Settings.GameClients[s.game]] || factorioWorlds[s.game].auto
	a.mu.Unlock()
	if err != nil {
		return "", false, err
	}
	a.refresh(s) // the last known address is still worth showing
	if s.server == "" {
		return "", false, nil
	}
	return s.login(), auto, nil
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
