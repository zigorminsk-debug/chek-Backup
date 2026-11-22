package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zigorminsk-debug/chek-Backup/internal/config"
	"github.com/zigorminsk-debug/chek-Backup/internal/imapx"
)

type fakeMailbox struct {
	headers  []imapx.Header
	bodies   map[uint32][]byte
	since    time.Time
	before   time.Time
	fetched  []uint32
	status   imapx.MailboxStatus
	fetchErr map[uint32]error
}

func (f *fakeMailbox) HeadersBetween(ctx context.Context, since, before time.Time) ([]imapx.Header, error) {
	f.since, f.before = since, before
	return f.headers, nil
}

func (f *fakeMailbox) RawMessage(ctx context.Context, uid uint32) ([]byte, error) {
	f.fetched = append(f.fetched, uid)
	if err := f.fetchErr[uid]; err != nil {
		return nil, err
	}
	if b, ok := f.bodies[uid]; ok {
		return b, nil
	}
	return []byte("Subject: x\r\n\r\n"), nil
}

func (f *fakeMailbox) Status() imapx.MailboxStatus { return f.status }

func opener(mb *fakeMailbox) Opener {
	return func(ctx context.Context) (Mailbox, func() error, error) {
		return mb, func() error { return nil }, nil
	}
}

var now = time.Date(2026, 11, 22, 12, 0, 0, 0, time.Local)

func hdr(uid uint32, at time.Time, from, subject string, size int64, seen bool) imapx.Header {
	h := imapx.Header{
		UID:          uid,
		Date:         at,
		InternalDate: at,
		From:         []string{from},
		To:           []string{"backup@csl.by"},
		Subject:      subject,
		Size:         size,
	}
	if seen {
		h.Flags = []string{`\Seen`}
	}
	return h
}

const withAttachment = "From: backup@csl.by\r\n" +
	"Subject: Report\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=\"b1\"\r\n" +
	"\r\n" +
	"--b1\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"Задание выполнено с ошибкой: недостаточно места\r\n" +
	"--b1\r\n" +
	"Content-Type: application/octet-stream; name=\"log.txt\"\r\n" +
	"Content-Disposition: attachment; filename=\"=?utf-8?B?0LbRg9GA0L3QsNC7LnR4dA==?=\"\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"aGVsbG8gd29ybGQ=\r\n" +
	"--b1--\r\n"

func newCollector(t *testing.T, mb *fakeMailbox) *Collector {
	t.Helper()
	cfg := config.Default()
	c, err := New(cfg, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c.WithOpener(opener(mb)).WithNow(func() time.Time { return now })
}

func TestCollectBuildsStatistics(t *testing.T) {
	day := func(d, h int) time.Time { return time.Date(2026, 11, d, h, 0, 0, 0, time.Local) }
	mb := &fakeMailbox{
		status: imapx.MailboxStatus{Exists: 120, UIDValidity: 7},
		headers: []imapx.Header{
			hdr(1, day(19, 3), "backup@csl.by", "Backup completed", 1000, true),
			// 20.11 — no report at all.
			hdr(2, day(20, 9), "news@example.com", "Новости", 5000, false),
			hdr(3, day(21, 3), "Служба <backup@csl.by>", "Отчёт о задании", 3000, false),
			hdr(4, day(22, 3), "backup@csl.by", "Резервное копирование завершено успешно", 2000, true),
			// Outside of the period, must be dropped.
			hdr(5, day(10, 3), "backup@csl.by", "Backup completed", 1000, true),
		},
		bodies: map[uint32][]byte{3: []byte(withAttachment)},
	}
	c := newCollector(t, mb)
	opt := Options{Since: day(19, 0), FetchBodies: true}
	rep, err := c.Collect(context.Background(), opt)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if rep.MailboxTotal != 120 || rep.UIDValidity != 7 {
		t.Errorf("статус ящика: %d / %d", rep.MailboxTotal, rep.UIDValidity)
	}
	if got := len(rep.Messages); got != 4 {
		t.Fatalf("писем %d, хотим 4", got)
	}
	if rep.Messages[0].UID != 4 || rep.Messages[3].UID != 1 {
		t.Errorf("сортировка: первый UID %d, последний %d", rep.Messages[0].UID, rep.Messages[3].UID)
	}
	s := rep.Summary
	if s.Total != 4 || s.Unread != 2 || s.TotalSize != 11000 {
		t.Errorf("итоги: %+v", s)
	}
	if s.Expected != 3 || s.Reports != 3 || s.Success != 2 || s.Failure != 1 || s.Unknown != 0 {
		t.Errorf("классификация: %+v", s)
	}
	if s.LastSuccess == nil || s.LastSuccess.UID != 4 {
		t.Errorf("последний успех: %+v", s.LastSuccess)
	}
	if s.LastFailure == nil || s.LastFailure.UID != 3 {
		t.Errorf("последняя ошибка: %+v", s.LastFailure)
	}
	if strings.Join(s.DaysWithoutReports, ",") != "2026-11-20" {
		t.Errorf("дни без отчётов: %v", s.DaysWithoutReports)
	}
	if strings.Join(s.DaysWithFailures, ",") != "2026-11-21" {
		t.Errorf("дни с ошибками: %v", s.DaysWithFailures)
	}
	if len(rep.Days) != 4 || rep.Days[3].Complete {
		t.Errorf("дни: %+v", rep.Days)
	}

	var failure Message
	for _, m := range rep.Messages {
		if m.UID == 3 {
			failure = m
		}
	}
	if failure.Class != "failure" || !strings.HasPrefix(failure.Rule, "текст:") {
		t.Errorf("письмо 3: класс %q правило %q", failure.Class, failure.Rule)
	}
	if len(failure.Attachments) != 1 || failure.Attachments[0].Name != "журнал.txt" || failure.Attachments[0].Size != 11 {
		t.Errorf("вложения: %+v", failure.Attachments)
	}
	if !strings.Contains(failure.Snippet, "недостаточно места") {
		t.Errorf("фрагмент: %q", failure.Snippet)
	}
	for _, m := range rep.Messages {
		if m.UID == 2 && (m.Class != "" || m.Expected) {
			t.Errorf("постороннее письмо классифицировано: %+v", m)
		}
	}
	if len(rep.Senders) != 2 || rep.Senders[0].Address != "backup@csl.by" || rep.Senders[0].Count != 3 {
		t.Errorf("отправители: %+v", rep.Senders)
	}
	if rep.Senders[0].Name != "Служба" {
		t.Errorf("имя отправителя: %q", rep.Senders[0].Name)
	}
	if !mb.since.Equal(day(19, 0)) || !mb.before.IsZero() {
		t.Errorf("период поиска: %s — %s", mb.since, mb.before)
	}

	text := rep.Text()
	for _, want := range []string{"Писем за период: 4", "успешных: 2, с ошибкой: 1", "20.11.2026", "НЕТ ПИСЬМА О БЭКАПЕ"} {
		if !strings.Contains(text, want) {
			t.Errorf("в тексте нет %q:\n%s", want, text)
		}
	}
}

func TestCollectOnlyExpectedAndBodyLimit(t *testing.T) {
	at := now.Add(-time.Hour)
	mb := &fakeMailbox{headers: []imapx.Header{
		hdr(1, at, "backup@csl.by", "Отчёт 1", 10, true),
		hdr(2, at.Add(-time.Minute), "backup@csl.by", "Отчёт 2", 10, true),
		hdr(3, at.Add(-2*time.Minute), "other@csl.by", "Привет", 10, true),
	}}
	c := newCollector(t, mb)
	rep, err := c.Collect(context.Background(), Options{FetchBodies: true, MaxBodies: 1, OnlyExpected: true})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(rep.Messages) != 2 {
		t.Fatalf("писем %d, хотим 2", len(rep.Messages))
	}
	if len(mb.fetched) != 1 || mb.fetched[0] != 1 {
		t.Errorf("загружены тела: %v", mb.fetched)
	}
	if len(rep.Notes) == 0 || !strings.Contains(rep.Notes[0], "лимит") {
		t.Errorf("нет замечания о лимите: %v", rep.Notes)
	}
	if rep.Summary.Unknown != 2 {
		t.Errorf("не распознано: %d", rep.Summary.Unknown)
	}
}

func TestCollectHeadersOnly(t *testing.T) {
	mb := &fakeMailbox{headers: []imapx.Header{hdr(1, now.Add(-time.Hour), "backup@csl.by", "Backup failed", 10, false)}}
	c := newCollector(t, mb)
	rep, err := c.Collect(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(mb.fetched) != 0 {
		t.Errorf("тела не должны загружаться: %v", mb.fetched)
	}
	if rep.Summary.Failure != 1 || rep.Messages[0].BodyLoaded {
		t.Errorf("итоги: %+v", rep.Summary)
	}
}

func TestCollectLoginError(t *testing.T) {
	c := newCollector(t, &fakeMailbox{})
	c.WithOpener(func(ctx context.Context) (Mailbox, func() error, error) {
		return nil, nil, errors.New("imapx: сервер отклонил вход")
	})
	rep, err := c.Collect(context.Background(), Options{})
	if err == nil || !strings.Contains(err.Error(), "войти") {
		t.Fatalf("ожидали ошибку входа, получили %v", err)
	}
	if rep == nil || rep.Account != "backup@csl.by" {
		t.Errorf("отчёт: %+v", rep)
	}
}

func TestExports(t *testing.T) {
	mb := &fakeMailbox{
		headers: []imapx.Header{hdr(3, now.Add(-time.Hour), "backup@csl.by", "Отчёт; \"важно\"", 3000, false)},
		bodies:  map[uint32][]byte{3: []byte(withAttachment)},
	}
	c := newCollector(t, mb)
	rep, err := c.Collect(context.Background(), Days(7, now))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	var csvBuf bytes.Buffer
	if err := WriteCSV(&csvBuf, rep); err != nil {
		t.Fatalf("WriteCSV: %v", err)
	}
	out := csvBuf.String()
	if !strings.HasPrefix(out, "\ufeffДата;") {
		t.Errorf("CSV без BOM или разделителя: %q", out[:20])
	}
	if !strings.Contains(out, `"Отчёт; ""важно"""`) || !strings.Contains(out, "журнал.txt") || !strings.Contains(out, ";ошибка;") {
		t.Errorf("CSV:\n%s", out)
	}

	var jsonBuf bytes.Buffer
	if err := WriteJSON(&jsonBuf, rep); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var back Report
	if err := json.Unmarshal(jsonBuf.Bytes(), &back); err != nil {
		t.Fatalf("JSON не читается: %v", err)
	}
	if len(back.Messages) != 1 || back.Summary.Failure != 1 || back.Messages[0].Attachments[0].Name != "журнал.txt" {
		t.Errorf("JSON: %+v", back.Summary)
	}

	dir := t.TempDir()
	files, err := Save(dir, rep)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	for _, p := range []string{files.CSV, files.JSON, files.Text} {
		if st, err := os.Stat(p); err != nil || st.Size() == 0 {
			t.Errorf("файл %s не записан: %v", p, err)
		}
	}
	custom := filepath.Join(dir, "sub", "report.json")
	if err := SaveAs(custom, rep); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	if data, _ := os.ReadFile(custom); !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		t.Errorf("SaveAs .json записал не JSON")
	}
}

func TestDaysOption(t *testing.T) {
	opt := Days(7, now)
	want := time.Date(2026, 11, 15, 0, 0, 0, 0, time.Local)
	if !opt.Since.Equal(want) || !opt.FetchBodies {
		t.Errorf("Days(7): %+v", opt)
	}
	if all := Days(0, now); !all.Since.IsZero() {
		t.Errorf("Days(0) должен означать весь ящик: %s", all.Since)
	}
}
