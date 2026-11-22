package clients

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zigorminsk-debug/chek-Backup/internal/collector"
	"github.com/zigorminsk-debug/chek-Backup/internal/config"
)

// Row is one client in the daily table.
type Row struct {
	Key     string `json:"key"`
	Name    string `json:"name"`
	Tracked bool   `json:"tracked"`
	// Failures is the number of failure reports inside the error window.
	Failures int `json:"failures"`
	// Fixed reports that a successful report arrived after the last failure.
	Fixed bool `json:"fixed"`
	// Silent reports that nothing arrived for longer than SilenceLimit.
	Silent             bool          `json:"silent"`
	Silence            time.Duration `json:"-"`
	SilenceLimit       time.Duration `json:"-"`
	LastSeen           time.Time     `json:"lastSeen"`
	LastSuccess        time.Time     `json:"lastSuccess,omitempty"`
	LastFailure        time.Time     `json:"lastFailure,omitempty"`
	LastSubject        string        `json:"lastSubject,omitempty"`
	LastFailureSubject string        `json:"lastFailureSubject,omitempty"`
}

// HasProblem reports whether the row must be shown in the daily table.
func (r Row) HasProblem() bool { return r.Tracked && (r.Failures > 0 || r.Silent) }

// rank orders the rows: open failures, fixed failures, silent, ok, untracked.
func (r Row) rank() int {
	switch {
	case !r.Tracked:
		return 5
	case r.Failures > 0 && !r.Fixed:
		return 0
	case r.Failures > 0:
		return 1
	case r.Silent:
		return 2
	default:
		return 3
	}
}

// StatusText describes the state of the client in Russian.
func (r Row) StatusText() string {
	if !r.Tracked {
		return "не отслеживается"
	}
	var parts []string
	if r.Failures > 0 {
		s := "ОШИБКА БЭКАПА"
		if r.Failures > 1 {
			s += fmt.Sprintf(" (%d)", r.Failures)
		}
		if r.Fixed {
			s += ", затем успешно"
		}
		parts = append(parts, s)
	}
	if r.Silent {
		parts = append(parts, "НЕТ ПИСЕМ "+FormatSilence(r.Silence))
	}
	if len(parts) == 0 {
		return "в порядке"
	}
	return strings.Join(parts, "; ")
}

// Table is the daily overview of the clients.
type Table struct {
	GeneratedAt  time.Time     `json:"generatedAt"`
	ErrorWindow  time.Duration `json:"-"`
	SilenceLimit time.Duration `json:"-"`
	Rows         []Row         `json:"rows"`
	Failed       int           `json:"failed"`
	Silent       int           `json:"silent"`
	OK           int           `json:"ok"`
	Untracked    int           `json:"untracked"`
	// UpdateError is set when the mailbox could not be read and the table
	// was built from the stored history only.
	UpdateError string `json:"updateError,omitempty"`
	// LastCollected is the moment the mailbox was last read successfully.
	LastCollected time.Time `json:"lastCollected,omitempty"`
	NewClients    []string  `json:"newClients,omitempty"`
}

// Problems returns the rows with failures or silence.
func (t *Table) Problems() []Row {
	var out []Row
	for _, r := range t.Rows {
		if r.HasProblem() {
			out = append(out, r)
		}
	}
	return out
}

// HasProblems reports whether at least one tracked client needs attention.
func (t *Table) HasProblems() bool { return t != nil && (t.Failed > 0 || t.Silent > 0) }

// Build creates the table from the stored history.
func Build(s *Store, cfg config.Clients, now time.Time) *Table {
	errWindow := time.Duration(cfg.ErrorWindowHours) * time.Hour
	silenceDefault := time.Duration(cfg.SilenceHours) * time.Hour
	t := &Table{GeneratedAt: now, ErrorWindow: errWindow, SilenceLimit: silenceDefault}
	if s == nil {
		return t
	}
	t.LastCollected = s.LastCollected
	since := now.Add(-errWindow)
	for _, c := range s.Clients {
		r := Row{
			Key:                c.Key,
			Name:               c.Name,
			Tracked:            c.Tracked(),
			LastSeen:           c.LastSeen,
			LastSuccess:        c.LastSuccess,
			LastFailure:        c.LastFailure,
			LastSubject:        c.LastSubject,
			LastFailureSubject: c.LastFailureSubject,
			SilenceLimit:       silenceDefault,
		}
		if c.SilenceHours > 0 {
			r.SilenceLimit = time.Duration(c.SilenceHours) * time.Hour
		}
		for _, ev := range c.Events {
			if ev.Result == "failure" && !ev.Time.Before(since) {
				r.Failures++
			}
		}
		r.Fixed = r.Failures > 0 && c.LastSuccess.After(c.LastFailure)
		if !c.LastSeen.IsZero() {
			r.Silence = now.Sub(c.LastSeen)
			r.Silent = r.Silence > r.SilenceLimit
		}
		switch {
		case !r.Tracked:
			t.Untracked++
		case r.Failures > 0:
			t.Failed++
			if r.Silent {
				t.Silent++
			}
		case r.Silent:
			t.Silent++
		default:
			t.OK++
		}
		t.Rows = append(t.Rows, r)
	}
	sort.SliceStable(t.Rows, func(i, j int) bool {
		a, b := t.Rows[i], t.Rows[j]
		if a.rank() != b.rank() {
			return a.rank() < b.rank()
		}
		if a.Silent && b.Silent && a.Silence != b.Silence {
			return a.Silence > b.Silence
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	return t
}

// Collect is the function that reads the mailbox.
type Collect func(ctx context.Context, opt collector.Options) (*collector.Report, error)

// Refresh reads the new messages (since the previous successful collection,
// with a day of overlap, or InitialDays for an empty list), records them in
// the store and builds the table. On a mailbox error the table is still built
// from the stored history and UpdateError is set.
func Refresh(ctx context.Context, cfg *config.Config, s *Store, collect Collect, now time.Time) (*Table, error) {
	opt := PlanOptions(cfg, s, now)
	rep, err := collect(ctx, opt)
	return Record(cfg, s, rep, err, now)
}

// PlanOptions returns the collection options for the next refresh.
func PlanOptions(cfg *config.Config, s *Store, now time.Time) collector.Options {
	since := now.AddDate(0, 0, -cfg.Clients.InitialDays)
	if !s.LastCollected.IsZero() {
		if overlap := s.LastCollected.Add(-24 * time.Hour); overlap.After(since) {
			since = overlap
		}
	}
	return collector.Options{
		Since:                  since,
		BodiesWhenUnclassified: true,
		MaxBodies:              500,
	}
}

// Record stores the result of a collection and builds the table. collectErr is
// the error of the collection, if any; the returned error is collectErr or a
// configuration problem.
func Record(cfg *config.Config, s *Store, rep *collector.Report, collectErr error, now time.Time) (*Table, error) {
	id, err := NewIdentifier(cfg)
	if err != nil {
		t := Build(s, cfg.Clients, now)
		t.UpdateError = err.Error()
		return t, err
	}
	var upd UpdateResult
	if rep != nil {
		upd = s.Update(rep, id, now)
		if collectErr == nil {
			s.LastCollected = rep.Until
		}
	}
	s.LastTable = now
	t := Build(s, cfg.Clients, now)
	t.NewClients = upd.NewClients
	if collectErr != nil {
		t.UpdateError = collectErr.Error()
	}
	return t, collectErr
}

// FormatSilence renders a duration as "5 ч" or "3 дн. 4 ч".
func FormatSilence(d time.Duration) string {
	if d <= 0 {
		return "0 ч"
	}
	h := int(d.Hours())
	if h < 48 {
		return fmt.Sprintf("%d ч", h)
	}
	days, rest := h/24, h%24
	if rest == 0 {
		return fmt.Sprintf("%d дн.", days)
	}
	return fmt.Sprintf("%d дн. %d ч", days, rest)
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("02.01.2006 15:04")
}

// Text renders the table as plain text.
func (t *Table) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Клиенты: состояние резервного копирования на %s\n", formatTime(t.GeneratedAt))
	fmt.Fprintf(&b, "Ошибки бэкапа (за %s): %d   Давно нет писем (более %s): %d   В порядке: %d   Не отслеживаются: %d\n",
		FormatSilence(t.ErrorWindow), t.Failed, FormatSilence(t.SilenceLimit), t.Silent, t.OK, t.Untracked)
	if t.UpdateError != "" {
		fmt.Fprintf(&b, "ВНИМАНИЕ: почту прочитать не удалось (%s), таблица построена по сохранённым данным (последнее чтение: %s)\n",
			t.UpdateError, formatTime(t.LastCollected))
	}
	if len(t.NewClients) > 0 {
		fmt.Fprintf(&b, "Новые клиенты: %s\n", strings.Join(t.NewClients, ", "))
	}
	problems := t.Problems()
	b.WriteString("\n")
	if len(problems) == 0 {
		b.WriteString("Проблем нет: у всех отслеживаемых клиентов нет ошибок и письма приходят вовремя.\n")
		return b.String()
	}
	for _, r := range problems {
		fmt.Fprintf(&b, "• %s — %s\n", r.Name, r.StatusText())
		fmt.Fprintf(&b, "    последнее письмо: %s, последний успех: %s, последняя ошибка: %s\n",
			formatTime(r.LastSeen), formatTime(r.LastSuccess), formatTime(r.LastFailure))
		if r.Failures > 0 && r.LastFailureSubject != "" {
			fmt.Fprintf(&b, "    тема ошибки: «%s»\n", r.LastFailureSubject)
		}
	}
	return b.String()
}

var csvHeader = []string{
	"Клиент", "Состояние", "Ошибок за окно", "Последняя ошибка", "Тема последней ошибки",
	"Последний успех", "Последнее письмо", "Без писем, ч", "Порог, ч", "Отслеживается", "Ключ",
}

// WriteCSV writes all rows as CSV for Excel (UTF-8 with BOM, ";").
func WriteCSV(w io.Writer, t *Table) error {
	if _, err := io.WriteString(w, "\ufeff"); err != nil {
		return err
	}
	cw := csv.NewWriter(w)
	cw.Comma = ';'
	cw.UseCRLF = true
	if err := cw.Write(csvHeader); err != nil {
		return err
	}
	for _, r := range t.Rows {
		tracked := "нет"
		if r.Tracked {
			tracked = "да"
		}
		if err := cw.Write([]string{
			r.Name,
			r.StatusText(),
			strconv.Itoa(r.Failures),
			formatTime(r.LastFailure),
			r.LastFailureSubject,
			formatTime(r.LastSuccess),
			formatTime(r.LastSeen),
			strconv.Itoa(int(r.Silence.Hours())),
			strconv.Itoa(int(r.SilenceLimit.Hours())),
			tracked,
			r.Key,
		}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// WriteText writes the text form of the table.
func WriteText(w io.Writer, t *Table) error {
	_, err := io.WriteString(w, t.Text())
	return err
}

// Save writes clients-YYYYMMDD-HHMM.csv and .txt into dir.
func Save(dir string, t *Table) (csvPath, txtPath string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	base := filepath.Join(dir, "clients-"+t.GeneratedAt.Local().Format("20060102-1504"))
	csvPath, txtPath = base+".csv", base+".txt"
	if err := writeFile(csvPath, t, WriteCSV); err != nil {
		return "", "", err
	}
	if err := writeFile(txtPath, t, WriteText); err != nil {
		return csvPath, "", err
	}
	return csvPath, txtPath, nil
}

// SaveAs writes the table to path: .csv as CSV, anything else as text.
func SaveAs(path string, t *Table) error {
	if strings.EqualFold(filepath.Ext(path), ".csv") {
		return writeFile(path, t, WriteCSV)
	}
	return writeFile(path, t, WriteText)
}

func writeFile(path string, t *Table, write func(io.Writer, *Table) error) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := write(f, t); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
