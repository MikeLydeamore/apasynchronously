package main

import (
	"bytes"
	"cmp"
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
	"unicode/utf16"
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
	Active string `json:"lastActivity,omitempty"` // RFC 3339, or empty if the slot has never been active

	Progress string `json:"progress,omitempty"`    // such as "unknown", "bk" or "soft_bk"
	Checked  string `json:"lastChecked,omitempty"` // when the slot was last marked BK or still BK, RFC 3339
	Owner    string `json:"owner,omitempty"`       // the Discord name on the claim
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
		Active    string `json:"last_activity"`
		Claimed   string `json:"effective_discord_username"`
		ClaimedBy string `json:"discord_username"`
		Progress  string `json:"progression_status"`
		Checked   string `json:"last_checked"`
	} `json:"games"`
}

func (a *App) getJSON(u string, v any) error {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "APAsynchronously")
	r, err := a.http.Do(req)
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
				Name: g.Name, Game: g.Game, Done: g.Done, Total: g.Total, Status: g.Status, Active: g.Active,
				Progress: g.Progress, Checked: g.Checked, Owner: cmp.Or(g.Claimed, g.ClaimedBy)}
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

// canMark reports whether the slot's BK status can be changed: not once it is done or forfeited, and
// not if an older version imported it, without its owner.
func (i *ImportedSlot) canMark() bool {
	return i.Owner != "" && i.Status != "done" && i.Status != "released"
}

// canStillBK follows CheeseTracker, which offers Still BK on a BK slot until it is done or forfeited.
func (i *ImportedSlot) canStillBK() bool {
	return i.canMark() && (i.Progress == "bk" || i.Progress == "soft_bk")
}

// markBK updates a slot on CheeseTracker. progress is "bk", "unblocked", or empty to press Still BK.
func (a *App) markBK(key, progress string) error {
	if progress != "" && progress != "bk" && progress != "unblocked" {
		return fmt.Errorf("unknown progress %q", progress)
	}
	a.mu.Lock()
	var slot ImportedSlot
	tracker := ""
	if i := a.data.Imported[key]; i != nil {
		slot = *i
		if as := a.data.Asyncs[i.Async]; as != nil {
			tracker = as.Tracker
		}
	}
	a.mu.Unlock()
	if tracker == "" {
		return errors.New("That slot isn't from CheeseTracker.")
	}

	// An update replaces everything the user can set on the slot, so start from its current values.
	var t struct {
		Games []map[string]json.RawMessage `json:"games"`
	}
	if err := a.getJSON(a.cheese+"/api/tracker/"+tracker, &t); err != nil {
		return fmt.Errorf("Couldn't read CheeseTracker: %w", err)
	}
	var game map[string]json.RawMessage
	var now struct {
		ID        int    `json:"id"`
		Status    string `json:"completion_status"`
		Progress  string `json:"progression_status"`
		Checked   string `json:"last_checked"`
		Claimed   string `json:"effective_discord_username"`
		ClaimedBy string `json:"discord_username"`
	}
	for _, g := range t.Games {
		if string(g["position"]) == strconv.Itoa(slot.Player) {
			game = g
		}
	}
	if b, err := json.Marshal(game); err != nil || game == nil || json.Unmarshal(b, &now) != nil {
		return fmt.Errorf("CheeseTracker no longer lists %s.", slot.Name)
	}
	if !strings.EqualFold(cmp.Or(now.Claimed, now.ClaimedBy), slot.Owner) {
		return fmt.Errorf("%s is no longer claimed by %q on CheeseTracker.", slot.Name, slot.Owner)
	}
	slot.Status, slot.Progress, slot.Checked = now.Status, now.Progress, now.Checked
	if !slot.canMark() || progress == "" && !slot.canStillBK() {
		if err := a.keepBK(key, slot); err != nil {
			return err
		}
		if !slot.canMark() {
			return fmt.Errorf("%s is already finished on CheeseTracker.", slot.Name)
		}
		return fmt.Errorf("%s isn't marked BK on CheeseTracker any more.", slot.Name)
	}

	owner, update := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for _, k := range []string{"claimed_by_ct_user_id", "discord_username"} {
		if v, ok := game[k]; ok {
			owner[k], update[k] = v, v
		}
	}
	for _, k := range []string{"discord_ping", "availability_status", "completion_status", "progression_status", "notes"} {
		update[k] = game[k]
	}
	// Like the website, marking a slot BK also counts as checking it, and unblocking it doesn't.
	if v, ok := game["last_checked"]; ok {
		update["last_checked"] = v
	}
	if progress != "unblocked" {
		slot.Checked = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		update["last_checked"], _ = json.Marshal(slot.Checked)
	}
	if progress != "" {
		slot.Progress = progress
		update["progression_status"], _ = json.Marshal(progress)
	}
	body, err := json.Marshal(update)
	if err != nil {
		return err
	}
	ifOwner, err := json.Marshal(owner)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, fmt.Sprintf("%s/api/tracker/%s/game/%d", a.cheese, tracker, now.ID), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "APAsynchronously")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-If-Owner-Is", asciiJSON(ifOwner)) // CheeseTracker refuses if the claim changed since the read
	r, err := a.http.Do(req)
	if err != nil {
		return fmt.Errorf("Couldn't update CheeseTracker: %w", err)
	}
	defer r.Body.Close()
	switch r.StatusCode {
	case http.StatusOK:
		return a.keepBK(key, slot)
	case http.StatusPreconditionFailed:
		return fmt.Errorf("The claim on %s just changed on CheeseTracker, so nothing was updated.", slot.Name)
	}
	return fmt.Errorf("Couldn't update CheeseTracker: it answered %s", r.Status)
}

// keepBK saves the parts of a slot that markBK learns, unless an import removed the slot meanwhile.
func (a *App) keepBK(key string, s ImportedSlot) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.data.Imported[key]
	if i == nil {
		return nil
	}
	i.Status, i.Progress, i.Checked = s.Status, s.Progress, s.Checked
	return a.data.save(a.dataPath)
}

// asciiJSON escapes JSON for use in a header, which can't carry other characters.
func asciiJSON(b []byte) string {
	var out strings.Builder
	for _, u := range utf16.Encode([]rune(string(b))) {
		if u < 0x80 {
			out.WriteByte(byte(u))
		} else {
			fmt.Fprintf(&out, `\u%04x`, u)
		}
	}
	return out.String()
}

// fetchPatch downloads a slot's patch from its Archipelago room into the output folder.
func (a *App) fetchPatch(dir string, s *slotInfo) (string, error) {
	room, err := url.Parse(s.room)
	if err != nil || !reShortID.MatchString(path.Base(room.Path)) {
		return "", errNoPatch
	}
	id := path.Base(room.Path)
	_, status, err := a.liveRoom(s.room)
	if err != nil {
		return "", err
	}
	for _, d := range status.Downloads {
		if d.Slot != s.player {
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
		_, factorio := factorioWorlds[s.game]
		if !isPatchExt(ext) && !(factorio && ext == ".zip") || reUnsafe.MatchString(ext[1:]) {
			return "", errNoPatch // a mod or settings file, which the Launcher can't open
		}
		name := fmt.Sprintf("P%d_%s_%s%s", s.player, reUnsafe.ReplaceAllString(s.name, "_"), id, ext)
		return savePatch(dir, name, r.Body)
	}
	return "", errNoPatch
}

// savePatch writes a patch into the output folder without replacing a different file.
func savePatch(dir, name string, body io.Reader) (string, error) {
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	ext := strings.ToLower(filepath.Ext(name))
	if !isPatchExt(ext) && ext != ".zip" {
		return "", errors.New("That isn't an Archipelago patch file.")
	}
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
