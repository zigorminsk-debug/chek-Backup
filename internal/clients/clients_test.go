package clients

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zigorminsk-debug/chek-Backup/internal/collector"
	"github.com/zigorminsk-debug/chek-Backup/internal/config"
)

var now = time.Date(2026, 11, 22, 9, 20, 0, 0, time.Local)

func msg(uid uint32, hoursAgo float64, from, subject, result string) collector.Message {
	return collector.Message{
		UID:       uid,
		Date:      now.Add(-time.Duration(hoursAgo * float64(time.Hour))),
		From:      []string{from},
		Subject:   subject,
		Result:    result,
		MessageID: "",
	}
}

func cfgWith(mod func(c *config.Config)) *config.Config {
	c := config.Default()
	if mod != nil {
		mod(c)
	}
	c.Normalize()
	return c
}

func TestCleanSubject(t *testing.T) {
	cases := map[string]string{
		"[Failed] Backup ACME (3 VMs) 21.11.2026": "ACME",
		"Re: Резервное копирование ООО Ромашка завершено успешно": "ООО Ромашка",
		"Ошибка бэкапа: сервер Альфа 03:00":                       "сервер Альфа",
		"[Success] Job Beta": "Beta",
	}
	for in, want := range cases {
		if got := CleanSubject(in); got != want {
			t.Errorf("CleanSubject(%q) = %q, хотим %q", in, got, want)
		}
	}
}

func TestIdentify(t *testing.T) {
	id, err := NewIdentifier(cfgWith(func(c *config.Config) {
		c.Clients.Rules = []string{"Ромашка = romashka|ромашк"}
	}))
	if err != nil {
		t.Fatal(err)
	}
	check := func(m collector.Message, wantKey, wantName string) {
		t.Helper()
		key, name, ok := id.Identify(m)
		if !ok || key != wantKey || name != wantName {
			t.Errorf("Identify(%v, %q) = %q %q %v, хотим %q %q", m.From, m.Subject, key, name, ok, wantKey, wantName)
		}
	}
	check(msg(1, 1, "Veeam <veeam@acme.by>", "Backup completed", "success"), "sender:veeam@acme.by", "veeam@acme.by")
	check(msg(2, 1, "srv@romashka.by", "Backup", "success"), "rule:ромашка", "Ромашка")
	// Sent from the mailbox itself: the client is taken from the subject.
	check(msg(3, 1, "backup@csl.by", "[Failed] Backup Альфа (2 VMs)", "failure"), "subject:альфа", "Альфа")

	ignored := msg(4, 1, "a@b.c", "x", "")
	ignored.Ignored = true
	if _, _, ok := id.Identify(ignored); ok {
		t.Error("проигнорированное письмо не должно относиться к клиенту")
	}

	byDomain, _ := NewIdentifier(cfgWith(func(c *config.Config) { c.Clients.GroupBy = config.GroupByDomain }))
	if key, name, _ := byDomain.Identify(msg(5, 1, "nas@beta.by", "x", "")); key != "domain:beta.by" || name != "beta.by" {
		t.Errorf("по домену: %q %q", key, name)
	}
	bySubject, _ := NewIdentifier(cfgWith(func(c *config.Config) {
		c.Clients.GroupBy = config.GroupBySubject
		c.Clients.SubjectPattern = `клиент:\s*(\S+)`
	}))
	if key, name, _ := bySubject.Identify(msg(6, 1, "x@y.z", "Отчёт, клиент: Гамма, ok", "")); key != "subject:гамма," || name != "Гамма," {
		t.Errorf("по шаблону темы: %q %q", key, name)
	}
}

func TestStoreAndTable(t *testing.T) {
	cfg := cfgWith(nil) // silence 48 h, error window 24 h
	id, _ := NewIdentifier(cfg)
	s := New(filepath.Join(t.TempDir(), "clients.json"))

	rep := &collector.Report{Mailbox: "INBOX", UIDValidity: 9, Messages: []collector.Message{
		msg(1, 10, "acme@acme.by", "Backup failed", "failure"),
		msg(2, 30, "acme@acme.by", "Backup completed", "success"),
		msg(3, 5, "beta@beta.by", "Backup completed", "success"),
		msg(4, 100, "gamma@gamma.by", "Backup completed", "success"), // silent > 48 h
		msg(5, 3, "delta@delta.by", "Backup failed", "failure"),
		msg(6, 1, "delta@delta.by", "Backup completed", "success"), // fixed later
		msg(7, 2, "news@shop.by", "Скидки", "unknown"),             // not a client
	}}
	upd := s.Update(rep, id, now)
	if len(upd.NewClients) != 5 || upd.NewEvents != 7 {
		t.Fatalf("обновление: %+v", upd)
	}
	// The same report again must not duplicate anything.
	if again := s.Update(rep, id, now); again.NewEvents != 0 || len(again.NewClients) != 0 {
		t.Errorf("повторное обновление: %+v", again)
	}
	if c := s.Find("sender:acme@acme.by"); c == nil || c.Messages != 2 || c.LastFailureSubject != "Backup failed" {
		t.Fatalf("клиент acme: %+v", c)
	}

	if err := s.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(s.Path())
	if err != nil || len(loaded.Clients) != 5 {
		t.Fatalf("Load: %v, клиентов %d", err, len(loaded.Clients))
	}

	tab := Build(loaded, cfg.Clients, now)
	if tab.Failed != 2 || tab.Silent != 1 || tab.OK != 1 || tab.Untracked != 1 {
		t.Fatalf("итоги таблицы: failed=%d silent=%d ok=%d untracked=%d", tab.Failed, tab.Silent, tab.OK, tab.Untracked)
	}
	order := []string{}
	for _, r := range tab.Rows {
		order = append(order, r.Name)
	}
	want := "acme@acme.by,delta@delta.by,gamma@gamma.by,beta@beta.by,news@shop.by"
	if strings.Join(order, ",") != want {
		t.Errorf("порядок строк: %v", order)
	}
	if !tab.Rows[1].Fixed || !strings.Contains(tab.Rows[1].StatusText(), "затем успешно") {
		t.Errorf("delta: %+v", tab.Rows[1])
	}
	if !strings.Contains(tab.Rows[2].StatusText(), "НЕТ ПИСЕМ 4 дн. 4 ч") {
		t.Errorf("gamma: %q", tab.Rows[2].StatusText())
	}

	text := tab.Text()
	for _, w := range []string{"acme@acme.by — ОШИБКА БЭКАПА", "gamma@gamma.by — НЕТ ПИСЕМ", "тема ошибки: «Backup failed»"} {
		if !strings.Contains(text, w) {
			t.Errorf("в тексте нет %q:\n%s", w, text)
		}
	}
	if strings.Contains(text, "beta@beta.by") {
		t.Errorf("клиент без проблем не должен попадать в текст:\n%s", text)
	}
	var buf bytes.Buffer
	if err := WriteCSV(&buf, tab); err != nil || !strings.HasPrefix(buf.String(), "\ufeffКлиент;") {
		t.Errorf("CSV: %v %q", err, buf.String())
	}

	// User edits: per client silence limit and switching tracking off.
	if err := loaded.Apply("sender:gamma@gamma.by", Edit{SilenceHours: 24 * 7}); err != nil {
		t.Fatal(err)
	}
	if err := loaded.Apply("sender:acme@acme.by", Edit{Tracking: TrackOff, Name: "ACME"}); err != nil {
		t.Fatal(err)
	}
	if err := loaded.Apply("sender:news@shop.by", Edit{Delete: true}); err != nil {
		t.Fatal(err)
	}
	tab = Build(loaded, cfg.Clients, now)
	if tab.Silent != 0 || tab.Failed != 1 || tab.Untracked != 1 || len(tab.Rows) != 4 {
		t.Errorf("после правок: %+v", tab)
	}
}

func TestRefresh(t *testing.T) {
	cfg := cfgWith(nil)
	s := New(filepath.Join(t.TempDir(), "clients.json"))
	var gotSince time.Time
	collect := func(ctx context.Context, opt collector.Options) (*collector.Report, error) {
		gotSince = opt.Since
		if !opt.BodiesWhenUnclassified || opt.FetchBodies {
			t.Errorf("ежедневный сбор должен загружать письма только при необходимости: %+v", opt)
		}
		return &collector.Report{Until: now, Messages: []collector.Message{
			msg(1, 2, "acme@acme.by", "Backup failed", "failure"),
		}}, nil
	}
	tab, err := Refresh(context.Background(), cfg, s, collect, now)
	if err != nil || tab.Failed != 1 || len(tab.NewClients) != 1 {
		t.Fatalf("Refresh: %v %+v", err, tab)
	}
	if want := now.AddDate(0, 0, -30); !gotSince.Equal(want) {
		t.Errorf("первый сбор с %s, хотим %s", gotSince, want)
	}
	if !s.LastCollected.Equal(now) || !s.LastTable.Equal(now) {
		t.Errorf("отметки: %s %s", s.LastCollected, s.LastTable)
	}

	later := now.Add(24 * time.Hour)
	failing := func(ctx context.Context, opt collector.Options) (*collector.Report, error) {
		gotSince = opt.Since
		return nil, errors.New("нет связи")
	}
	tab, err = Refresh(context.Background(), cfg, s, failing, later)
	if err == nil || tab.UpdateError == "" || !strings.Contains(tab.Text(), "почту прочитать не удалось") {
		t.Errorf("ошибка чтения должна отражаться в таблице: %v %+v", err, tab)
	}
	if want := now.Add(-24 * time.Hour); !gotSince.Equal(want) {
		t.Errorf("повторный сбор с %s, хотим %s", gotSince, want)
	}
	if len(tab.Rows) != 1 {
		t.Errorf("таблица по сохранённым данным: %+v", tab.Rows)
	}
}
