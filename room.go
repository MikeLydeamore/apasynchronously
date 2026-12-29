package main

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"sync"
	"time"
)

// Archipelago hosts are community run, so the app only contacts them when the user launches
// something, never in the background, and shares one answer between launches in the same room.
const roomCacheTime = 2 * time.Minute

// wakeWaits is how long to wait before each check on a room that is waking up.
var wakeWaits = []time.Duration{4 * time.Second, 6 * time.Second, 10 * time.Second}

type roomStatus struct {
	Port      int        `json:"last_port"`
	Activity  string     `json:"last_activity"`
	Timeout   int        `json:"timeout"`
	Players   [][]string `json:"players"`
	Downloads []struct {
		Slot     int    `json:"slot"`
		Download string `json:"download"`
	} `json:"downloads"`
}

type room struct {
	mu      sync.Mutex // held while asking, so simultaneous launches share the answer
	url     *url.URL
	fetched time.Time
	status  roomStatus
}

func (a *App) room(link string) (*room, error) {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || !reShortID.MatchString(path.Base(u.Path)) {
		return nil, errors.New("unknown room address")
	}
	a.roomsMu.Lock()
	defer a.roomsMu.Unlock()
	if a.rooms == nil {
		a.rooms = map[string]*room{}
	}
	if a.rooms[link] == nil {
		a.rooms[link] = &room{url: u}
	}
	return a.rooms[link], nil
}

func (r *room) fetch(a *App) error {
	var s roomStatus
	api := r.url.ResolveReference(&url.URL{Path: "/api/room_status/" + path.Base(r.url.Path)})
	if err := a.getJSON(api.String(), &s); err != nil {
		return err
	}
	r.status, r.fetched = s, time.Now()
	return nil
}

func (r *room) addr() string {
	if r.status.Port <= 0 {
		return ""
	}
	return net.JoinHostPort(r.url.Hostname(), strconv.Itoa(r.status.Port))
}

func (r *room) asleep() bool {
	last, err := http.ParseTime(r.status.Activity)
	return err == nil && time.Since(last) > time.Duration(r.status.Timeout)*time.Second
}

// liveRoom returns a room's address and details, waking the room if it has gone to sleep.
func (a *App) liveRoom(link string) (string, roomStatus, error) {
	r, err := a.room(link)
	if err != nil {
		return "", roomStatus{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.fetched) < roomCacheTime {
		return r.addr(), r.status, nil
	}
	if err := r.fetch(a); err != nil {
		return "", roomStatus{}, err
	}
	if r.addr() != "" && !r.asleep() {
		return r.addr(), r.status, nil
	}
	// Opening the room page is what starts a sleeping room.
	page, err := a.http.Get(r.url.String())
	if err != nil {
		return r.addr(), r.status, err
	}
	page.Body.Close()
	for _, wait := range a.waits {
		time.Sleep(wait)
		if err = r.fetch(a); err != nil || r.addr() == "" {
			continue
		}
		if c, derr := net.DialTimeout("tcp", r.addr(), 2*time.Second); derr == nil {
			c.Close()
			break
		}
	}
	return r.addr(), r.status, err
}
