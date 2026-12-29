package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const cheeseURL = "https://cheesetrackers.theincrediblewheelofchee.se"

var (
	reTracker  = regexp.MustCompile(`(?:^|/tracker/)([A-Za-z0-9_-]{22})(?:[/?#]|$)`)
	reShortID  = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	reUnsafe   = regexp.MustCompile(`[^\p{L}\p{N}_-]+`)
	errNoPatch = errors.New("this room has no patch for that slot")
)

// ImportedSlot is a slot read from CheeseTracker.
type ImportedSlot struct {
	Async  string `json:"async"`
	Player int    `json:"player"`
	Name   string `json:"name"`
	Game   string `json:"game"`
	Done   int    `json:"checksDone"`
	Total  int    `json:"checksTotal"`
	Status string `json:"status"`
}

type cheeseTracker struct {
	Title    string `json:"title"`
	RoomLink string `json:"room_link"`
	RoomHost string `json:"room_host"`
	LastPort int    `json:"last_port"`
	Games    []struct {
		Position  int    `json:"position"`
		Name      string `json:"name"`
		Game      string `json:"game"`
		Done      int    `json:"checks_done"`
		Total     int    `json:"checks_total"`
		Status    string `json:"completion_status"`
		Claimed   string `json:"effective_discord_username"`
		ClaimedBy string `json:"discord_username"`
	} `json:"games"`
}

func (a *App) getJSON(u string, v any) error {
	r, err := a.http.Get(u)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", r.Request.URL.Host, r.Status)
	}
	return json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(v)
}

// importCheese adds or refreshes the slots that user has claimed on a CheeseTracker page.
func (a *App) importCheese(link, user string) error {
	link, user = strings.TrimSpace(link), strings.TrimPrefix(strings.TrimSpace(user), "@")
	m := reTracker.FindStringSubmatch(link)
	if m == nil {
		return errors.New("That doesn't look like a CheeseTracker link.")
	}
	if user == "" {
		return errors.New("Enter the Discord name you claim slots with.")
	}
	var t cheeseTracker
	if err := a.getJSON(a.cheese+"/api/tracker/"+m[1], &t); err != nil {
		return fmt.Errorf("Couldn't read CheeseTracker: %w", err)
	}

	// Website patches carry the room ID in their filename, so using it here lines the two up.
	mw := "ct-" + m[1]
	if u, err := url.Parse(t.RoomLink); err == nil && reShortID.MatchString(path.Base(u.Path)) {
		mw = path.Base(u.Path)
	}
	id := "mw:" + mw
	slots := map[string]*ImportedSlot{}
	for _, g := range t.Games {
		if strings.EqualFold(g.Claimed, user) || strings.EqualFold(g.ClaimedBy, user) {
			slots[mw+"/P"+strconv.Itoa(g.Position)] = &ImportedSlot{Async: id, Player: g.Position,
				Name: g.Name, Game: g.Game, Done: g.Done, Total: g.Total, Status: g.Status}
		}
	}
	if len(slots) == 0 {
		return fmt.Errorf("No slots there are claimed by %q.", user)
	}

	for key, s := range a.data.Imported {
		if s.Async == id {
			delete(a.data.Imported, key)
		}
	}
	for key, s := range slots {
		a.data.Imported[key] = s
	}
	as := a.data.Asyncs[id]
	if as == nil {
		as = &Async{}
		a.data.Asyncs[id] = as
	}
	if as.Name == "" {
		as.Name = t.Title
	}
	as.Tracker, as.Room, as.Server = m[1], t.RoomLink, ""
	if t.RoomHost != "" && t.LastPort > 0 {
		as.Server = t.RoomHost + ":" + strconv.Itoa(t.LastPort)
	}
	a.data.Settings.Discord = user
	return nil
}

// fetchPatch downloads a slot's patch from its Archipelago room into the output folder.
func (a *App) fetchPatch(key string, s *ImportedSlot) (string, error) {
	as := a.data.Asyncs[s.Async]
	if as == nil {
		return "", errNoPatch
	}
	room, err := url.Parse(as.Room)
	if err != nil || room.Scheme != "https" || !reShortID.MatchString(path.Base(room.Path)) {
		return "", errNoPatch
	}
	id := path.Base(room.Path)
	var status struct {
		Downloads []struct {
			Slot     int    `json:"slot"`
			Download string `json:"download"`
		} `json:"downloads"`
	}
	if err := a.getJSON(room.ResolveReference(&url.URL{Path: "/api/room_status/" + id}).String(), &status); err != nil {
		return "", err
	}
	for _, d := range status.Downloads {
		if d.Slot != s.Player {
			continue
		}
		u, err := room.Parse(d.Download)
		if err != nil || u.Host != room.Host || u.Scheme != room.Scheme {
			return "", errNoPatch
		}
		r, err := a.http.Get(u.String())
		if err != nil {
			return "", err
		}
		defer r.Body.Close()
		if r.StatusCode != http.StatusOK {
			return "", fmt.Errorf("%s answered %s", u.Host, r.Status)
		}
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Disposition"))
		ext := strings.ToLower(filepath.Ext(filepath.Base(params["filename"])))
		if !isPatchExt(ext) || reUnsafe.MatchString(ext[1:]) {
			return "", errNoPatch // a mod or settings file, which the Launcher can't open
		}
		name := fmt.Sprintf("P%d_%s_%s%s", s.Player, reUnsafe.ReplaceAllString(s.Name, "_"), id, ext)
		return a.savePatch(name, r.Body)
	}
	return "", errNoPatch
}

// savePatch writes a patch into the output folder without replacing a different file.
func (a *App) savePatch(name string, body io.Reader) (string, error) {
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	ext := strings.ToLower(filepath.Ext(name))
	if !isPatchExt(ext) && ext != ".zip" {
		return "", errors.New("That isn't an Archipelago patch file.")
	}
	dir := a.data.Settings.OutputDir
	tmp, err := os.CreateTemp(dir, "download-*.tmp")
	if err != nil {
		return "", fmt.Errorf("Can't write to the output folder: %w", err)
	}
	defer os.Remove(tmp.Name())
	const limit = 512 << 20
	n, err := io.Copy(tmp, io.LimitReader(body, limit+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", errors.New("That file is too large to be a patch.")
	}
	if ext == ".zip" {
		if m := readManifest(tmp.Name()); m == nil || m.Player == nil {
			return "", errors.New("That zip isn't a file for a single Archipelago slot.")
		}
	}
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	for i := 0; ; i++ {
		dest := filepath.Join(dir, name)
		if i > 0 {
			dest = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, filepath.Ext(name)))
		}
		if _, err := os.Lstat(dest); err == nil {
			continue
		}
		if err := os.Rename(tmp.Name(), dest); err != nil {
			return "", err
		}
		now := time.Now()
		os.Chtimes(dest, now, now)
		return dest, nil
	}
}
