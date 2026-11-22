// Package collector logs in to the mailbox with the configured login and
// password and gathers information about the messages of a period: who sent
// them, when, their size, flags, attachments and — for the backup reports —
// whether they announce a successful or a failed backup. The result is a
// Report with per message rows and aggregated statistics (by sender and by
// day) that can be shown in the UI or exported to CSV, JSON and text.
package collector

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"sort"
	"strings"
	"time"

	"github.com/zigorminsk-debug/chek-Backup/internal/checker"
	"github.com/zigorminsk-debug/chek-Backup/internal/config"
	"github.com/zigorminsk-debug/chek-Backup/internal/imapx"
	"github.com/zigorminsk-debug/chek-Backup/internal/logx"
	"github.com/zigorminsk-debug/chek-Backup/internal/rules"
)

// DefaultMaxBodies is the default number of message bodies downloaded during
// one collection.
const DefaultMaxBodies = 200

// maxDays caps the per day statistics (ten years).
const maxDays = 3660

// snippetRunes is the length of the text fragment kept for every message.
const snippetRunes = 300

// Mailbox is the subset of the IMAP client used by the collector.
type Mailbox interface {
	HeadersBetween(ctx context.Context, since, before time.Time) ([]imapx.Header, error)
	RawMessage(ctx context.Context, uid uint32) ([]byte, error)
}

// statusReporter is implemented by mailboxes that know the folder size.
type statusReporter interface {
	Status() imapx.MailboxStatus
}

// Opener connects to a mailbox and returns a function that closes it again.
type Opener func(ctx context.Context) (Mailbox, func() error, error)

// IMAPOpener returns an Opener that logs in to the configured IMAP server.
func IMAPOpener(cfg *config.Config) Opener {
	return func(ctx context.Context) (Mailbox, func() error, error) {
		client, err := checker.DialIMAP(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		return client, client.Close, nil
	}
}

// Options control what is collected.
type Options struct {
	// Since is the beginning of the period. Zero means the whole folder.
	Since time.Time
	// Until is the end of the period. Zero means "up to now".
	Until time.Time
	// FetchBodies downloads the messages to detect attachments, keep a
	// text fragment and classify reports by their text. Without it only the
	// headers are read and reports are classified by the subject.
	FetchBodies bool
	// MaxBodies caps the number of downloaded messages (newest first).
	MaxBodies int
	// BodiesWhenUnclassified downloads a message (within MaxBodies) only
	// when its subject does not reveal success or failure. It is ignored
	// when FetchBodies is set.
	BodiesWhenUnclassified bool
	// OnlyExpected keeps only messages from the expected senders.
	OnlyExpected bool
	// Location is used to group messages by day; time.Local by default.
	Location *time.Location
	// Progress, if set, is called while the messages are processed.
	Progress func(stage string, done, total int)
}

// Days returns Options for today and the n previous full days, starting at
// midnight local time (n <= 0 means the whole folder).
func Days(n int, now time.Time) Options {
	opt := Options{FetchBodies: true, MaxBodies: DefaultMaxBodies}
	if n > 0 {
		opt.Since = dayStart(now.In(time.Local)).AddDate(0, 0, -n)
	}
	return opt
}

// Message describes one message of the mailbox.
type Message struct {
	UID       uint32    `json:"uid"`
	Date      time.Time `json:"date"`
	Received  time.Time `json:"received,omitempty"`
	From      []string  `json:"from"`
	To        []string  `json:"to,omitempty"`
	Cc        []string  `json:"cc,omitempty"`
	Subject   string    `json:"subject"`
	MessageID string    `json:"messageId,omitempty"`
	Size      int64     `json:"size"`
	Seen      bool      `json:"seen"`
	Flags     []string  `json:"flags,omitempty"`
	// Expected reports whether the sender is one of the expected senders.
	Expected bool `json:"fromExpectedSender"`
	// Ignored reports whether the message matches an ignore rule.
	Ignored bool `json:"ignored,omitempty"`
	// Class is "success", "failure" or "unknown" for backup reports (from
	// an expected sender and not ignored) and empty for other messages.
	Class string `json:"class,omitempty"`
	// Result is the classification of every message that is not ignored,
	// regardless of the sender ("success", "failure", "unknown"). It is used
	// for the per client statistics where reports come from many senders.
	Result string `json:"result,omitempty"`
	// Rule describes the pattern that decided the class.
	Rule        string             `json:"rule,omitempty"`
	BodyLoaded  bool               `json:"bodyLoaded"`
	Snippet     string             `json:"snippet,omitempty"`
	Attachments []imapx.Attachment `json:"attachments,omitempty"`
	Error       string             `json:"error,omitempty"`
}

// Time returns the date that is used for sorting and grouping: the Date
// header, or the server receive time when the header is missing.
func (m Message) Time() time.Time {
	if !m.Date.IsZero() {
		return m.Date
	}
	return m.Received
}

// IsReport reports whether the message is a backup report.
func (m Message) IsReport() bool { return m.Class != "" }

// SenderStat aggregates the messages of one sender address.
type SenderStat struct {
	Address  string    `json:"address"`
	Name     string    `json:"name,omitempty"`
	Count    int       `json:"count"`
	Unread   int       `json:"unread"`
	Size     int64     `json:"size"`
	First    time.Time `json:"first"`
	Last     time.Time `json:"last"`
	Expected bool      `json:"expected"`
}

// DayStat aggregates the messages of one calendar day.
type DayStat struct {
	// Date is the day in "2006-01-02" form (local time).
	Date     string `json:"date"`
	Total    int    `json:"total"`
	Reports  int    `json:"reports"`
	Success  int    `json:"success"`
	Failure  int    `json:"failure"`
	Unknown  int    `json:"unknown"`
	Size     int64  `json:"size"`
	Complete bool   `json:"complete"`
}

// Summary holds the totals of a report.
type Summary struct {
	Total           int       `json:"total"`
	Unread          int       `json:"unread"`
	TotalSize       int64     `json:"totalSize"`
	WithAttachments int       `json:"withAttachments"`
	Attachments     int       `json:"attachments"`
	BodiesLoaded    int       `json:"bodiesLoaded"`
	Expected        int       `json:"fromExpectedSenders"`
	Ignored         int       `json:"ignored"`
	Reports         int       `json:"reports"`
	Success         int       `json:"success"`
	Failure         int       `json:"failure"`
	Unknown         int       `json:"unknown"`
	First           time.Time `json:"first,omitempty"`
	Last            time.Time `json:"last,omitempty"`
	LastSuccess     *Message  `json:"lastSuccess,omitempty"`
	LastFailure     *Message  `json:"lastFailure,omitempty"`
	// DaysWithoutReports lists complete days without a single backup
	// report ("2006-01-02").
	DaysWithoutReports []string `json:"daysWithoutReports,omitempty"`
	// DaysWithFailures lists days with at least one failure report.
	DaysWithFailures []string `json:"daysWithFailures,omitempty"`
}

// Report is the result of one collection.
type Report struct {
	Account         string        `json:"account"`
	Host            string        `json:"host"`
	Mailbox         string        `json:"mailbox"`
	ExpectedSenders []string      `json:"expectedSenders,omitempty"`
	CollectedAt     time.Time     `json:"collectedAt"`
	Since           time.Time     `json:"since,omitempty"`
	Until           time.Time     `json:"until"`
	Duration        time.Duration `json:"-"`
	DurationSeconds float64       `json:"durationSeconds"`
	// MailboxTotal is the number of messages in the folder (EXISTS), or -1
	// when unknown.
	MailboxTotal int          `json:"mailboxTotal"`
	UIDValidity  uint32       `json:"uidValidity,omitempty"`
	Messages     []Message    `json:"messages"`
	Summary      Summary      `json:"summary"`
	Senders      []SenderStat `json:"senders"`
	Days         []DayStat    `json:"days"`
	Notes        []string     `json:"notes,omitempty"`
}

// Collector gathers information about the messages of a mailbox.
type Collector struct {
	cfg     *config.Config
	matcher *rules.Matcher
	log     *logx.Logger
	open    Opener
	now     func() time.Time
}

// New builds a collector for the configured mailbox.
func New(cfg *config.Config, log *logx.Logger) (*Collector, error) {
	if cfg == nil {
		return nil, errors.New("collector: нет настроек")
	}
	matcher, err := rules.New(cfg.Rules)
	if err != nil {
		return nil, err
	}
	return &Collector{
		cfg:     cfg,
		matcher: matcher,
		log:     log,
		open:    IMAPOpener(cfg),
		now:     time.Now,
	}, nil
}

// WithOpener overrides the mailbox connection (tests).
func (c *Collector) WithOpener(o Opener) *Collector {
	if o != nil {
		c.open = o
	}
	return c
}

// WithNow overrides the clock (tests).
func (c *Collector) WithNow(now func() time.Time) *Collector {
	if now != nil {
		c.now = now
	}
	return c
}

// Collect logs in to the mailbox and gathers information about the messages
// of the requested period. On a failure after the login a partial report is
// returned together with the error.
func (c *Collector) Collect(ctx context.Context, opt Options) (*Report, error) {
	started := c.now()
	loc := opt.Location
	if loc == nil {
		loc = time.Local
	}
	if opt.MaxBodies <= 0 {
		opt.MaxBodies = DefaultMaxBodies
	}
	until := opt.Until
	if until.IsZero() {
		until = started
	}
	rep := &Report{
		Account:         c.cfg.IMAP.Username,
		Host:            c.cfg.IMAP.Host,
		Mailbox:         c.cfg.IMAP.Mailbox,
		ExpectedSenders: c.matcher.Senders(),
		CollectedAt:     started,
		Since:           opt.Since,
		Until:           until,
		MailboxTotal:    -1,
	}
	if !opt.Since.IsZero() && !opt.Since.Before(until) {
		return rep, fmt.Errorf("начало периода (%s) должно быть раньше конца (%s)",
			checker.FormatTime(opt.Since), checker.FormatTime(until))
	}
	c.infof("Сбор информации по письмам %s@%s (папка %s): период %s",
		rep.Account, rep.Host, rep.Mailbox, periodText(opt.Since, until))
	progress(opt, "Подключение к почтовому ящику", 0, 0)

	mailbox, closeFn, err := c.open(ctx)
	if err != nil {
		c.errorf("Сбор информации: нет связи с почтовым ящиком: %v", err)
		return rep, fmt.Errorf("не удалось войти в почтовый ящик: %w", err)
	}
	if closeFn != nil {
		defer func() { _ = closeFn() }()
	}
	if sr, ok := mailbox.(statusReporter); ok {
		st := sr.Status()
		rep.MailboxTotal = st.Exists
		rep.UIDValidity = st.UIDValidity
	}

	progress(opt, "Чтение заголовков писем", 0, 0)
	// SEARCH works with calendar days: BEFORE is exclusive, so the day
	// after the end of the period is requested and the exact bounds are
	// applied below.
	var before time.Time
	if !opt.Until.IsZero() {
		before = opt.Until.AddDate(0, 0, 1)
	}
	headers, err := mailbox.HeadersBetween(ctx, opt.Since, before)
	if err != nil && len(headers) == 0 {
		c.errorf("Сбор информации: не удалось прочитать письма: %v", err)
		return rep, fmt.Errorf("не удалось прочитать письма: %w", err)
	}
	var partialErr error
	if err != nil {
		partialErr = err
		rep.Notes = append(rep.Notes, fmt.Sprintf("Заголовки прочитаны не полностью: %v", err))
	}

	for _, h := range headers {
		ts := h.InternalDate
		if ts.IsZero() {
			ts = h.Date
		}
		if !ts.IsZero() {
			if !opt.Since.IsZero() && ts.Before(opt.Since) {
				continue
			}
			if !opt.Until.IsZero() && ts.After(opt.Until) {
				continue
			}
		}
		msg := Message{
			UID:       h.UID,
			Date:      h.Date,
			Received:  h.InternalDate,
			From:      h.From,
			To:        h.To,
			Cc:        h.Cc,
			Subject:   h.Subject,
			MessageID: h.MessageID,
			Size:      h.Size,
			Seen:      h.Seen(),
			Flags:     h.Flags,
			Expected:  c.matcher.SenderMatches(h.From),
		}
		if opt.OnlyExpected && !msg.Expected {
			continue
		}
		rep.Messages = append(rep.Messages, msg)
	}
	sort.SliceStable(rep.Messages, func(i, j int) bool {
		return rep.Messages[i].Time().After(rep.Messages[j].Time())
	})

	bodies := 0
	limitNoted := false
	total := len(rep.Messages)
	for i := range rep.Messages {
		if err := ctx.Err(); err != nil {
			partialErr = err
			rep.Notes = append(rep.Notes, fmt.Sprintf("Сбор прерван: обработано писем %d из %d", i, total))
			break
		}
		m := &rep.Messages[i]
		progress(opt, "Анализ писем", i, total)
		text := ""
		needBody := opt.FetchBodies
		if !needBody && opt.BodiesWhenUnclassified && !c.matcher.SubjectOnly() {
			needBody = c.matcher.ClassifySubject(m.Subject).Class == rules.Unknown
		}
		if needBody {
			if bodies < opt.MaxBodies {
				raw, fetchErr := mailbox.RawMessage(ctx, m.UID)
				bodies++
				if fetchErr != nil {
					m.Error = fetchErr.Error()
					c.warnf("Не удалось загрузить письмо UID %d «%s»: %v", m.UID, m.Subject, fetchErr)
				} else {
					d := imapx.Analyze(raw)
					m.BodyLoaded = true
					if m.Subject == "" {
						m.Subject = d.Subject
					}
					text = d.Text
					m.Snippet = snippet(text, snippetRunes)
					m.Attachments = d.Attachments
				}
			} else if !limitNoted {
				limitNoted = true
				rep.Notes = append(rep.Notes, fmt.Sprintf(
					"Достигнут лимит загрузки писем (%d): у более старых писем вложения и текст не анализировались", opt.MaxBodies))
			}
		}
		m.Ignored = c.matcher.Ignored(m.Subject, text)
		if !m.Ignored {
			out := c.matcher.Classify(m.Subject, text)
			m.Result = out.Class.String()
			if out.Pattern != "" {
				m.Rule = out.Field + ": " + out.Pattern
			}
			if m.Expected {
				m.Class = m.Result
			}
		}
	}
	progress(opt, "Анализ писем", total, total)

	c.summarize(rep, loc)
	rep.Duration = c.now().Sub(started)
	rep.DurationSeconds = rep.Duration.Round(time.Millisecond).Seconds()
	c.infof("Сбор информации завершён: писем %d, о бэкапе %d (успешных %d, с ошибкой %d), за %s",
		rep.Summary.Total, rep.Summary.Reports, rep.Summary.Success, rep.Summary.Failure, rep.Duration.Round(time.Millisecond))
	return rep, partialErr
}

// summarize fills Summary, Senders and Days from the messages.
func (c *Collector) summarize(rep *Report, loc *time.Location) {
	s := &rep.Summary
	senders := map[string]*SenderStat{}
	days := map[string]*DayStat{}

	for i := range rep.Messages {
		m := rep.Messages[i]
		t := m.Time()
		s.Total++
		s.TotalSize += m.Size
		if !m.Seen {
			s.Unread++
		}
		if m.BodyLoaded {
			s.BodiesLoaded++
		}
		if len(m.Attachments) > 0 {
			s.WithAttachments++
			s.Attachments += len(m.Attachments)
		}
		if m.Expected {
			s.Expected++
		}
		if m.Ignored {
			s.Ignored++
		}
		if !t.IsZero() {
			if s.First.IsZero() || t.Before(s.First) {
				s.First = t
			}
			if s.Last.IsZero() || t.After(s.Last) {
				s.Last = t
			}
		}
		switch m.Class {
		case rules.Success.String():
			s.Reports++
			s.Success++
			if s.LastSuccess == nil {
				cp := m
				s.LastSuccess = &cp
			}
		case rules.Failure.String():
			s.Reports++
			s.Failure++
			if s.LastFailure == nil {
				cp := m
				s.LastFailure = &cp
			}
		case rules.Unknown.String():
			s.Reports++
			s.Unknown++
		}

		addr, name := senderKey(m.From)
		st, ok := senders[addr]
		if !ok {
			st = &SenderStat{Address: addr, Name: name, Expected: m.Expected}
			senders[addr] = st
		}
		st.Count++
		st.Size += m.Size
		if !m.Seen {
			st.Unread++
		}
		if st.Name == "" {
			st.Name = name
		}
		if !t.IsZero() {
			if st.First.IsZero() || t.Before(st.First) {
				st.First = t
			}
			if st.Last.IsZero() || t.After(st.Last) {
				st.Last = t
			}
		}

		if !t.IsZero() {
			key := t.In(loc).Format("2006-01-02")
			d, ok := days[key]
			if !ok {
				d = &DayStat{Date: key}
				days[key] = d
			}
			d.Total++
			d.Size += m.Size
			switch m.Class {
			case rules.Success.String():
				d.Reports++
				d.Success++
			case rules.Failure.String():
				d.Reports++
				d.Failure++
			case rules.Unknown.String():
				d.Reports++
				d.Unknown++
			}
		}
	}

	for _, st := range senders {
		rep.Senders = append(rep.Senders, *st)
	}
	sort.SliceStable(rep.Senders, func(i, j int) bool {
		a, b := rep.Senders[i], rep.Senders[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Address < b.Address
	})

	// Every calendar day of the period gets a row, including empty days:
	// they are exactly the days without a backup report.
	start := rep.Since
	if start.IsZero() {
		start = s.First
	}
	end := rep.Until
	if start.IsZero() || end.IsZero() {
		return
	}
	startDay := dayStart(start.In(loc))
	endDay := dayStart(end.In(loc))
	if endDay.Sub(startDay) > maxDays*24*time.Hour {
		startDay = dayStart(endDay.AddDate(0, 0, -maxDays))
		rep.Notes = append(rep.Notes, fmt.Sprintf("Статистика по дням ограничена последними %d днями", maxDays))
	}
	periodStart := startDay
	if !rep.Since.IsZero() {
		periodStart = rep.Since.In(loc)
	}
	periodEnd := end.In(loc)
	for day := startDay; !day.After(endDay); day = day.AddDate(0, 0, 1) {
		key := day.Format("2006-01-02")
		d := days[key]
		if d == nil {
			d = &DayStat{Date: key}
		}
		// A day is complete when the whole day lies inside the period:
		// only then a missing report means that the backup did not run.
		d.Complete = !day.Before(periodStart) && !day.AddDate(0, 0, 1).After(periodEnd)
		rep.Days = append(rep.Days, *d)
		if d.Complete && d.Reports == 0 {
			s.DaysWithoutReports = append(s.DaysWithoutReports, key)
		}
		if d.Failure > 0 {
			s.DaysWithFailures = append(s.DaysWithFailures, key)
		}
	}
}

func dayStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// senderKey returns the lower case address and the display name of the first
// From value.
func senderKey(from []string) (address, name string) {
	if len(from) == 0 {
		return "(без отправителя)", ""
	}
	raw := strings.TrimSpace(from[0])
	if a, err := mail.ParseAddress(raw); err == nil {
		return strings.ToLower(a.Address), a.Name
	}
	if lt := strings.LastIndexByte(raw, '<'); lt >= 0 && strings.HasSuffix(raw, ">") {
		return strings.ToLower(strings.TrimSpace(raw[lt+1 : len(raw)-1])), strings.Trim(strings.TrimSpace(raw[:lt]), `"`)
	}
	return strings.ToLower(raw), ""
}

func snippet(text string, max int) string {
	text = strings.Join(strings.Fields(text), " ")
	r := []rune(text)
	if len(r) <= max {
		return text
	}
	return string(r[:max-1]) + "…"
}

func progress(opt Options, stage string, done, total int) {
	if opt.Progress != nil {
		opt.Progress(stage, done, total)
	}
}

func periodText(since, until time.Time) string {
	if since.IsZero() {
		return "все письма по " + checker.FormatTime(until)
	}
	return "с " + checker.FormatTime(since) + " по " + checker.FormatTime(until)
}

func (c *Collector) infof(format string, args ...any) {
	if c.log != nil {
		c.log.Infof(format, args...)
	}
}

func (c *Collector) warnf(format string, args ...any) {
	if c.log != nil {
		c.log.Warnf(format, args...)
	}
}

func (c *Collector) errorf(format string, args ...any) {
	if c.log != nil {
		c.log.Errorf(format, args...)
	}
}
