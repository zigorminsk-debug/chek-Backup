package clients

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zigorminsk-debug/chek-Backup/internal/collector"
)

// Tracking modes of a client.
const (
	// TrackAuto: the client is tracked once at least one of its messages
	// was recognised as a backup report (success or failure). Senders of
	// unrelated mail therefore do not show up as "silent clients".
	TrackAuto = "auto"
	// TrackOn: always tracked.
	TrackOn = "on"
	// TrackOff: never reported.
	TrackOff = "off"
)

// Retention is how long individual events are kept.
const Retention = 120 * 24 * time.Hour

// maxEvents caps the events kept per client.
const maxEvents = 1000

// Event is one message attributed to a client.
type Event struct {
	Key     string    `json:"key"`
	Time    time.Time `json:"time"`
	Result  string    `json:"result"`
	Subject string    `json:"subject"`
	From    string    `json:"from,omitempty"`
}

// Client is one sender of backup reports.
type Client struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	// Tracking is TrackAuto, TrackOn or TrackOff.
	Tracking string `json:"tracking"`
	// SilenceHours overrides the global limit for this client (0 = default).
	SilenceHours       int       `json:"silenceHours,omitempty"`
	FirstSeen          time.Time `json:"firstSeen"`
	LastSeen           time.Time `json:"lastSeen"`
	LastSuccess        time.Time `json:"lastSuccess,omitempty"`
	LastFailure        time.Time `json:"lastFailure,omitempty"`
	LastSubject        string    `json:"lastSubject,omitempty"`
	LastFailureSubject string    `json:"lastFailureSubject,omitempty"`
	Messages           int       `json:"messages"`
	Events             []Event   `json:"events,omitempty"`
}

// Tracked reports whether the client takes part in the daily table.
func (c *Client) Tracked() bool {
	switch c.Tracking {
	case TrackOn:
		return true
	case TrackOff:
		return false
	default:
		return !c.LastSuccess.IsZero() || !c.LastFailure.IsZero()
	}
}

// Store is the persistent list of clients (clients.json).
type Store struct {
	Version       int       `json:"version"`
	UpdatedAt     time.Time `json:"updatedAt"`
	LastCollected time.Time `json:"lastCollected,omitempty"`
	LastTable     time.Time `json:"lastTable,omitempty"`
	Clients       []*Client `json:"clients"`

	path string
}

// Load reads the store from path; a missing file yields an empty store.
func Load(path string) (*Store, error) {
	s := &Store{Version: 1, path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return s, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return &Store{Version: 1, path: path}, fmt.Errorf("clients: %s: %w", path, err)
	}
	s.path = path
	return s, nil
}

// New returns an empty store that is saved to path.
func New(path string) *Store { return &Store{Version: 1, path: path} }

// Path returns the file of the store.
func (s *Store) Path() string { return s.path }

// Save writes the store atomically.
func (s *Store) Save() error {
	if s.path == "" {
		return errors.New("clients: не задан файл списка клиентов")
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	s.sort()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) sort() {
	sort.SliceStable(s.Clients, func(i, j int) bool {
		return strings.ToLower(s.Clients[i].Name) < strings.ToLower(s.Clients[j].Name)
	})
}

// Find returns the client with the given key or nil.
func (s *Store) Find(key string) *Client {
	for _, c := range s.Clients {
		if c.Key == key {
			return c
		}
	}
	return nil
}

// UpdateResult describes what Update changed.
type UpdateResult struct {
	NewClients []string
	NewEvents  int
}

// Update attributes the messages of a report to clients and records them.
// Messages that were already recorded (same Message-ID or UID) are skipped,
// so overlapping periods can be collected again safely.
func (s *Store) Update(rep *collector.Report, id *Identifier, now time.Time) UpdateResult {
	var res UpdateResult
	if rep == nil || id == nil {
		return res
	}
	for _, m := range rep.Messages {
		key, name, ok := id.Identify(m)
		if !ok {
			continue
		}
		t := m.Time()
		if t.IsZero() {
			continue
		}
		c := s.Find(key)
		if c == nil {
			c = &Client{Key: key, Name: name, Tracking: TrackAuto, FirstSeen: t}
			s.Clients = append(s.Clients, c)
			res.NewClients = append(res.NewClients, name)
		}
		evKey := eventKey(rep, m)
		result := m.Result
		if result == "" {
			result = "unknown"
		}
		if i := c.eventIndex(evKey); i >= 0 {
			// Already known; a later collection may have read the body
			// and recognised a report that was "unknown" before.
			if c.Events[i].Result == "unknown" && result != "unknown" {
				c.Events[i].Result = result
				c.apply(c.Events[i])
			}
			continue
		}
		ev := Event{Key: evKey, Time: t, Result: result, Subject: m.Subject, From: strings.Join(m.From, ", ")}
		c.Events = append(c.Events, ev)
		c.Messages++
		c.apply(ev)
		res.NewEvents++
	}
	s.prune(now)
	s.UpdatedAt = now
	return res
}

func eventKey(rep *collector.Report, m collector.Message) string {
	if id := strings.TrimSpace(m.MessageID); id != "" {
		return "mid:" + strings.ToLower(id)
	}
	return fmt.Sprintf("uid:%s:%d:%d", strings.ToLower(rep.Mailbox), rep.UIDValidity, m.UID)
}

func (c *Client) eventIndex(key string) int {
	for i := len(c.Events) - 1; i >= 0; i-- {
		if c.Events[i].Key == key {
			return i
		}
	}
	return -1
}

// apply updates the aggregated fields with one event.
func (c *Client) apply(ev Event) {
	if c.FirstSeen.IsZero() || ev.Time.Before(c.FirstSeen) {
		c.FirstSeen = ev.Time
	}
	if ev.Time.After(c.LastSeen) || c.LastSeen.IsZero() {
		c.LastSeen = ev.Time
		c.LastSubject = ev.Subject
	}
	switch ev.Result {
	case "success":
		if ev.Time.After(c.LastSuccess) {
			c.LastSuccess = ev.Time
		}
	case "failure":
		if ev.Time.After(c.LastFailure) {
			c.LastFailure = ev.Time
			c.LastFailureSubject = ev.Subject
		}
	}
}

func (s *Store) prune(now time.Time) {
	limit := now.Add(-Retention)
	for _, c := range s.Clients {
		sort.SliceStable(c.Events, func(i, j int) bool { return c.Events[i].Time.Before(c.Events[j].Time) })
		start := 0
		for start < len(c.Events) && c.Events[start].Time.Before(limit) {
			start++
		}
		if len(c.Events)-start > maxEvents {
			start = len(c.Events) - maxEvents
		}
		if start > 0 {
			c.Events = append([]Event(nil), c.Events[start:]...)
		}
	}
}

// Edit describes a change of one client made by the user.
type Edit struct {
	Name         string
	Tracking     string
	SilenceHours int
	Delete       bool
}

// Apply changes a client. Deleting removes it together with its history; it
// reappears with the next report it sends.
func (s *Store) Apply(key string, e Edit) error {
	for i, c := range s.Clients {
		if c.Key != key {
			continue
		}
		if e.Delete {
			s.Clients = append(s.Clients[:i], s.Clients[i+1:]...)
			return nil
		}
		if name := strings.TrimSpace(e.Name); name != "" {
			c.Name = name
		}
		switch e.Tracking {
		case TrackAuto, TrackOn, TrackOff:
			c.Tracking = e.Tracking
		case "":
		default:
			return fmt.Errorf("неизвестный режим отслеживания %q", e.Tracking)
		}
		if e.SilenceHours < 0 {
			return errors.New("порог «нет писем» не может быть отрицательным")
		}
		c.SilenceHours = e.SilenceHours
		return nil
	}
	return fmt.Errorf("клиент %q не найден", key)
}
