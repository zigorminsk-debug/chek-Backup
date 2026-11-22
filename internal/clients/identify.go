// Package clients keeps the list of clients that send backup reports to the
// mailbox. Every collection of messages attributes each report to a client
// (by a rule, by the sender address, domain, name or by the subject) and
// stores the events in clients.json. From that history the daily table is
// built: which clients had backup failures recently and which clients have
// not sent anything for too long.
package clients

import (
	"net/mail"
	"regexp"
	"strings"
	"unicode"

	"github.com/zigorminsk-debug/chek-Backup/internal/collector"
	"github.com/zigorminsk-debug/chek-Backup/internal/config"
)

type rule struct {
	name string
	re   *regexp.Regexp
}

// Identifier attributes messages to clients.
type Identifier struct {
	groupBy      string
	subjectRe    *regexp.Regexp
	rules        []rule
	own          string
	onlyExpected bool
}

// NewIdentifier builds an Identifier from the configuration.
func NewIdentifier(cfg *config.Config) (*Identifier, error) {
	id := &Identifier{
		groupBy:      cfg.Clients.GroupBy,
		own:          strings.ToLower(strings.TrimSpace(cfg.IMAP.Username)),
		onlyExpected: cfg.Clients.OnlyExpectedSenders,
	}
	if p := strings.TrimSpace(cfg.Clients.SubjectPattern); p != "" {
		re, err := regexp.Compile("(?i)" + p)
		if err != nil {
			return nil, err
		}
		id.subjectRe = re
	}
	for _, line := range cfg.Clients.Rules {
		if strings.TrimSpace(line) == "" {
			continue
		}
		name, pattern, err := config.ParseClientRule(line)
		if err != nil {
			return nil, err
		}
		id.rules = append(id.rules, rule{name: name, re: regexp.MustCompile("(?i)" + pattern)})
	}
	return id, nil
}

// Identify returns the client key and display name of a message. ok is false
// for messages that do not belong to any client (ignored messages, or senders
// outside the expected list when that restriction is enabled).
func (id *Identifier) Identify(m collector.Message) (key, name string, ok bool) {
	if m.Ignored {
		return "", "", false
	}
	if id.onlyExpected && !m.Expected {
		return "", "", false
	}
	from := strings.Join(m.From, ", ")
	text := from + "\n" + m.Subject
	for _, r := range id.rules {
		if r.re.MatchString(text) {
			return "rule:" + strings.ToLower(r.name), r.name, true
		}
	}

	addr, display := firstAddress(m.From)
	mode := id.groupBy
	// Reports sent from the mailbox address itself cannot be told apart by
	// the sender, the subject is the only thing that names the client.
	if addr != "" && addr == id.own && mode != config.GroupBySubject {
		mode = config.GroupBySubject
	}
	switch mode {
	case config.GroupByDomain:
		if at := strings.LastIndexByte(addr, '@'); at >= 0 && at < len(addr)-1 {
			d := addr[at+1:]
			return "domain:" + d, d, true
		}
	case config.GroupByName:
		if display != "" {
			return "name:" + strings.ToLower(display), display, true
		}
	case config.GroupBySubject:
		if n := id.subjectName(m.Subject); n != "" {
			return "subject:" + strings.ToLower(n), n, true
		}
	}
	if addr == "" {
		return "", "", false
	}
	return "sender:" + addr, addr, true
}

// subjectName extracts the client name from a subject: the first group of the
// configured pattern, or the subject without status words, dates and numbers.
func (id *Identifier) subjectName(subject string) string {
	if id.subjectRe != nil {
		if mm := id.subjectRe.FindStringSubmatch(subject); len(mm) > 1 {
			return strings.TrimSpace(mm[1])
		}
		return ""
	}
	return CleanSubject(subject)
}

func firstAddress(from []string) (addr, name string) {
	if len(from) == 0 {
		return "", ""
	}
	raw := strings.TrimSpace(from[0])
	if a, err := mail.ParseAddress(raw); err == nil {
		return strings.ToLower(a.Address), strings.TrimSpace(a.Name)
	}
	if lt := strings.LastIndexByte(raw, '<'); lt >= 0 && strings.HasSuffix(raw, ">") {
		return strings.ToLower(strings.TrimSpace(raw[lt+1 : len(raw)-1])), strings.Trim(strings.TrimSpace(raw[:lt]), `"`)
	}
	if strings.Contains(raw, "@") {
		return strings.ToLower(raw), ""
	}
	return "", raw
}

var (
	bracketRe = regexp.MustCompile(`\[[^\]]*\]|\([^)]*\)`)
	prefixRe  = regexp.MustCompile(`(?i)^\s*((re|fw|fwd|ответ|пересл)\s*:\s*)+`)
)

// statusPrefixes are word beginnings that describe the outcome or the report
// itself, not the client.
var statusPrefixes = []string{
	"success", "succeeded", "fail", "warning", "error", "complete", "finished", "ok",
	"успеш", "ошиб", "заверш", "выполн", "сбой", "предупрежд", "неудач", "не", "с", "без",
	// Generic words of backup reports that do not name the client.
	"backup", "бэкап", "бекап", "резервн", "копирован", "отчет", "отчёт", "report", "job", "задани",
}

// CleanSubject removes "Re:", bracketed tags, status words, dates, times and
// numbers from a subject, leaving the part that usually names the client or
// the backup job: "[Failed] Backup ACME (3 VMs) 21.11.2026" → "ACME".
func CleanSubject(subject string) string {
	s := prefixRe.ReplaceAllString(subject, "")
	s = bracketRe.ReplaceAllString(s, " ")
	words := strings.Fields(s)
	out := make([]string, 0, len(words))
	for _, w := range words {
		core := strings.TrimFunc(w, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		if core == "" || !hasLetter(core) || isStatusWord(core) {
			continue
		}
		out = append(out, strings.TrimRight(w, ".,;:!-—–"))
	}
	return strings.TrimSpace(strings.Join(out, " "))
}

func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

func isStatusWord(w string) bool {
	lw := strings.ToLower(w)
	for _, p := range statusPrefixes {
		if len([]rune(p)) <= 2 {
			if lw == p {
				return true
			}
			continue
		}
		if strings.HasPrefix(lw, p) {
			return true
		}
	}
	return false
}
