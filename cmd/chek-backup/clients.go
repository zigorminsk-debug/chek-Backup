package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/zigorminsk-debug/chek-Backup/internal/clients"
	"github.com/zigorminsk-debug/chek-Backup/internal/collector"
	"github.com/zigorminsk-debug/chek-Backup/internal/config"
	"github.com/zigorminsk-debug/chek-Backup/internal/logx"
	"github.com/zigorminsk-debug/chek-Backup/internal/platform"
	"github.com/zigorminsk-debug/chek-Backup/internal/scheduler"
	"github.com/zigorminsk-debug/chek-Backup/internal/state"
)

// openClientStore loads clients.json; a corrupt file is kept as a backup copy
// and an empty list is started.
func openClientStore(log *logx.Logger) *clients.Store {
	path, err := platform.ClientsPath()
	if err != nil {
		if log != nil {
			log.Errorf("не удалось определить файл списка клиентов: %v", err)
		}
		return clients.New("")
	}
	st, err := clients.Load(path)
	if err != nil {
		backup := fmt.Sprintf("%s.broken-%s", path, time.Now().Format("20060102-150405"))
		_ = os.Rename(path, backup)
		if log != nil {
			log.Errorf("список клиентов повреждён и переименован в %s: %v", backup, err)
		}
		return clients.New(path)
	}
	return st
}

func (c *controller) loadClients() {
	st := openClientStore(c.log)
	c.clientsMu.Lock()
	c.clients = st
	c.clientsMu.Unlock()
	c.log.Infof("список клиентов: %d (файл %s)", len(st.Clients), st.Path())
}

// startClientsScheduler (re)creates the scheduler of the daily client table.
func (c *controller) startClientsScheduler() {
	c.mu.Lock()
	old := c.clientsSched
	c.clientsSched = nil
	cfg := c.cfg
	c.mu.Unlock()
	if old != nil {
		old.Stop()
	}
	if !cfg.Clients.Enabled {
		c.log.Infof("ежедневная таблица клиентов выключена")
		return
	}
	hour, minute, err := cfg.Clients.Time()
	if err != nil {
		c.log.Errorf("время таблицы клиентов не задано: %v", err)
		return
	}
	sched := scheduler.New(hour, minute)
	sched.Location = time.Local
	sched.OnRun = func(ctx context.Context) {
		c.runClients("по расписанию", true)
	}
	sched.Start(c.ctx)
	c.mu.Lock()
	c.clientsSched = sched
	c.mu.Unlock()
	c.log.Infof("следующая таблица клиентов: %s", sched.NextRun().Format("02.01.2006 15:04"))
}

// clientsOverdue reports whether today's table time has passed without a
// table being built (the computer was off or the phone app was closed).
func (c *controller) clientsOverdue(now time.Time) bool {
	c.mu.Lock()
	cfg := c.cfg
	c.mu.Unlock()
	if !cfg.Clients.Enabled {
		return false
	}
	hour, minute, err := cfg.Clients.Time()
	if err != nil {
		return false
	}
	slot := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, time.Local)
	if now.Before(slot) {
		return false
	}
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	return c.clients == nil || c.clients.LastTable.Before(slot)
}

// catchUpClients builds the missed table of today shortly after the start.
func (c *controller) catchUpClients() {
	if !c.clientsOverdue(time.Now()) {
		return
	}
	delay := 20 * time.Second
	if c.autostart {
		delay = 90 * time.Second
	}
	go func() {
		select {
		case <-time.After(delay):
			if c.clientsOverdue(time.Now()) {
				c.runClients("пропущенная по расписанию", true)
			}
		case <-c.ctx.Done():
		}
	}()
}

// runClients reads the new mail, updates the client list and shows the table
// with backup failures and silent clients.
func (c *controller) runClients(reason string, open bool) {
	if !c.clientsRun.TryLock() {
		c.log.Infof("таблица клиентов (%s) пропущена: предыдущая ещё строится", reason)
		return
	}
	defer c.clientsRun.Unlock()
	c.log.Infof("таблица клиентов: запуск (%s)", reason)
	c.ui.SetClientsBusy(true)
	defer c.ui.SetClientsBusy(false)

	c.mu.Lock()
	cfg := c.cfg
	c.mu.Unlock()

	now := time.Now()
	c.clientsMu.Lock()
	if c.clients == nil {
		c.clients = openClientStore(c.log)
	}
	opt := clients.PlanOptions(cfg, c.clients, now)
	c.clientsMu.Unlock()

	ctx, cancel := context.WithTimeout(c.ctx, 30*time.Minute)
	defer cancel()
	rep, collectErr := collectReport(ctx, cfg, c.log, opt)

	c.clientsMu.Lock()
	table, err := clients.Record(cfg, c.clients, rep, collectErr, time.Now())
	saveErr := c.clients.Save()
	c.clientsMu.Unlock()
	if err != nil {
		c.log.Errorf("таблица клиентов: почта не прочитана, показаны сохранённые данные: %v", err)
	}
	if saveErr != nil {
		c.log.Errorf("не удалось сохранить список клиентов: %v", saveErr)
	}
	c.saveClientsTable(table)
	c.log.Infof("таблица клиентов: ошибки у %d, давно нет писем от %d, в порядке %d, не отслеживаются %d",
		table.Failed, table.Silent, table.OK, table.Untracked)

	show := open && (table.HasProblems() || cfg.Clients.ShowWhenOK || table.UpdateError != "")
	c.ui.ShowClients(table, show)
	if open {
		c.ui.NotifyClients(table)
	}
}

func (c *controller) saveClientsTable(table *clients.Table) {
	dir, err := platform.ReportsDir()
	if err != nil {
		c.log.Warnf("не удалось создать папку отчётов: %v", err)
		return
	}
	csvPath, txtPath, err := clients.Save(dir, table)
	if err != nil {
		c.log.Warnf("не удалось сохранить таблицу клиентов: %v", err)
		return
	}
	c.log.Infof("таблица клиентов сохранена: %s, %s", csvPath, txtPath)
}

// collectReport runs one collection with the given configuration.
func collectReport(ctx context.Context, cfg *config.Config, log *logx.Logger, opt collector.Options) (*collector.Report, error) {
	coll, err := collector.New(cfg, log)
	if err != nil {
		return nil, err
	}
	return coll.Collect(ctx, opt)
}

// recordClients adds the messages of a manual collection to the client list.
func (c *controller) recordClients(cfg *config.Config, rep *collector.Report) {
	if rep == nil || len(rep.Messages) == 0 {
		return
	}
	id, err := clients.NewIdentifier(cfg)
	if err != nil {
		c.log.Warnf("правила клиентов: %v", err)
		return
	}
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	if c.clients == nil {
		c.clients = openClientStore(c.log)
	}
	upd := c.clients.Update(rep, id, time.Now())
	if err := c.clients.Save(); err != nil {
		c.log.Warnf("не удалось сохранить список клиентов: %v", err)
	}
	if len(upd.NewClients) > 0 {
		c.log.Infof("новые клиенты: %s", strings.Join(upd.NewClients, ", "))
	}
}

// clientsTable builds the table from the stored history without reading mail.
func (c *controller) clientsTable() *clients.Table {
	c.mu.Lock()
	cfg := c.cfg
	c.mu.Unlock()
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	return clients.Build(c.clients, cfg.Clients, time.Now())
}

// editClient applies a change made in the client window.
func (c *controller) editClient(key string, e clients.Edit) (*clients.Table, error) {
	c.mu.Lock()
	cfg := c.cfg
	c.mu.Unlock()
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	if c.clients == nil {
		return nil, fmt.Errorf("список клиентов не загружен")
	}
	if err := c.clients.Apply(key, e); err != nil {
		return nil, err
	}
	if err := c.clients.Save(); err != nil {
		return nil, err
	}
	return clients.Build(c.clients, cfg.Clients, time.Now()), nil
}

// clientInfo returns a copy of one client with its history.
func (c *controller) clientInfo(key string) (clients.Client, bool) {
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	if c.clients == nil {
		return clients.Client{}, false
	}
	cl := c.clients.Find(key)
	if cl == nil {
		return clients.Client{}, false
	}
	cp := *cl
	cp.Events = append([]clients.Event(nil), cl.Events...)
	return cp, true
}

// runClientsCLI implements the -clients command line mode.
func runClientsCLI(cfg *config.Config, log *logx.Logger) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	st := openClientStore(log)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	table, err := clients.Refresh(ctx, cfg, st, func(ctx context.Context, opt collector.Options) (*collector.Report, error) {
		return collectReport(ctx, cfg, log, opt)
	}, time.Now())
	if saveErr := st.Save(); saveErr != nil && log != nil {
		log.Errorf("не удалось сохранить список клиентов: %v", saveErr)
	}
	fmt.Fprint(os.Stdout, table.Text())
	if dir, dirErr := platform.ReportsDir(); dirErr == nil {
		if csvPath, txtPath, saveErr := clients.Save(dir, table); saveErr == nil {
			fmt.Fprintln(os.Stdout, "Сохранено:", csvPath)
			fmt.Fprintln(os.Stdout, "Сохранено:", txtPath)
		}
	}
	return err
}

// checkOverdue reports whether today's mailbox check time has passed without a
// check (the phone app was not running at that moment).
func (c *controller) checkOverdue(now time.Time) bool {
	c.mu.Lock()
	cfg := c.cfg
	c.mu.Unlock()
	hour, minute, err := cfg.Schedule.Time()
	if err != nil {
		return false
	}
	slot := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, time.Local)
	if now.Before(slot) {
		return false
	}
	st := state.Load(c.statePath)
	return st == nil || st.LastCheck.Before(slot)
}

// onForeground catches up the scheduled work that was missed while the app
// was not running. On Android the system stops background apps, so the
// daily check and the client table are done when the app is opened.
func (c *controller) onForeground() {
	now := time.Now()
	if c.checkOverdue(now) {
		c.checkNow("при открытии приложения")
	}
	if c.clientsOverdue(now) {
		c.runClients("при открытии приложения", true)
	}
}
