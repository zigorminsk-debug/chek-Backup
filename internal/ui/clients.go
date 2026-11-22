package ui

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/widget"

	"github.com/zigorminsk-debug/chek-Backup/internal/checker"
	"github.com/zigorminsk-debug/chek-Backup/internal/clients"
	"github.com/zigorminsk-debug/chek-Backup/internal/platform"
)

var clientColumns = []struct {
	Title string
	Width float32
}{
	{"Клиент", 220},
	{"Состояние", 230},
	{"Ошибок", 70},
	{"Последняя ошибка", 130},
	{"Последний успех", 130},
	{"Последнее письмо", 130},
	{"Тема последней ошибки", 300},
}

var trackingOptions = []struct {
	Label string
	Mode  string
}{
	{"Автоматически (если присылает отчёты о бэкапе)", clients.TrackAuto},
	{"Отслеживать всегда", clients.TrackOn},
	{"Не отслеживать", clients.TrackOff},
}

// clientsWindow shows the daily table of the clients.
type clientsWindow struct {
	ui *UI
	w  fyne.Window

	header       *widget.Label
	onlyProblems *widget.Check
	refreshBtn   *widget.Button
	busy         *widget.ProgressBarInfinite
	table        *widget.Table

	mu    sync.Mutex
	data  *clients.Table
	rows  []clients.Row
	isBus bool
}

// ShowClientsWindow opens the client table built from the stored history.
func (u *UI) ShowClientsWindow() {
	var t *clients.Table
	if u.cb.ClientsTable != nil {
		t = u.cb.ClientsTable()
	}
	u.ShowClients(t, true)
}

// ShowClients updates the client window with a new table and optionally
// brings it to the front.
func (u *UI) ShowClients(t *clients.Table, open bool) {
	fyne.Do(func() {
		if u.clientsWin == nil {
			if !open {
				return
			}
			u.clientsWin = u.buildClientsWindow()
		}
		if t != nil {
			u.clientsWin.setTable(t)
		}
		if open {
			u.clientsOpen = true
			u.clientsWin.w.Show()
			u.clientsWin.w.RequestFocus()
		}
	})
}

// SetClientsBusy shows that the client table is being rebuilt.
func (u *UI) SetClientsBusy(busy bool) {
	fyne.Do(func() {
		u.mu.Lock()
		u.clientsBusy = busy
		u.mu.Unlock()
		if u.clientsWin != nil {
			u.clientsWin.setBusy(busy)
		}
		u.refreshTray()
	})
}

// NotifyClients sends a desktop notification with the summary of the table.
func (u *UI) NotifyClients(t *clients.Table) {
	if t == nil {
		return
	}
	u.mu.Lock()
	cfg := u.cfg
	u.mu.Unlock()
	title := "Chek Backup: клиенты в порядке"
	var parts []string
	if t.Failed > 0 {
		parts = append(parts, fmt.Sprintf("ошибки бэкапа у %d", t.Failed))
	}
	if t.Silent > 0 {
		parts = append(parts, fmt.Sprintf("давно нет писем от %d", t.Silent))
	}
	content := fmt.Sprintf("Отслеживается клиентов: %d, проблем нет.", t.Failed+t.Silent+t.OK)
	if len(parts) > 0 {
		title = "Chek Backup: проблемы у клиентов"
		names := make([]string, 0, 5)
		for i, r := range t.Problems() {
			if i == 5 {
				names = append(names, "…")
				break
			}
			names = append(names, r.Name)
		}
		content = strings.Join(parts, ", ") + ": " + strings.Join(names, ", ")
	}
	if t.UpdateError != "" {
		content += " (почта не прочитана, данные на " + checker.FormatTime(t.LastCollected) + ")"
	}
	fyne.Do(func() {
		u.app.SendNotification(&fyne.Notification{Title: title, Content: content})
	})
	if cfg != nil && cfg.Notify.Sound && t.HasProblems() {
		platform.Beep(platform.BeepWarning)
	}
}

func (u *UI) buildClientsWindow() *clientsWindow {
	w := u.app.NewWindow("Chek Backup — клиенты")
	w.SetIcon(u.appIcon)
	cw := &clientsWindow{ui: u, w: w}

	cw.header = widget.NewLabel("Список клиентов ещё не собран. Нажмите «Обновить сейчас».")
	cw.header.Wrapping = fyne.TextWrapWord
	cw.onlyProblems = widget.NewCheck("Только клиенты с проблемами", func(bool) { cw.applyFilter() })
	cw.refreshBtn = widget.NewButton("Обновить сейчас", func() {
		if u.cb.RefreshClients != nil {
			u.cb.RefreshClients()
		}
	})
	cw.refreshBtn.Importance = widget.HighImportance
	cw.busy = widget.NewProgressBarInfinite()
	cw.busy.Hide()

	cw.table = widget.NewTable(
		func() (int, int) {
			cw.mu.Lock()
			defer cw.mu.Unlock()
			return len(cw.rows), len(clientColumns)
		},
		func() fyne.CanvasObject {
			l := widget.NewLabel("")
			l.Truncation = fyne.TextTruncateEllipsis
			return l
		},
		func(id widget.TableCellID, obj fyne.CanvasObject) {
			l := obj.(*widget.Label)
			text, important := cw.cell(id.Row, id.Col)
			l.SetText(text)
			if important != (l.TextStyle.Bold) {
				l.TextStyle = fyne.TextStyle{Bold: important}
				l.Refresh()
			}
		},
	)
	cw.table.ShowHeaderRow = true
	cw.table.CreateHeader = func() fyne.CanvasObject {
		l := widget.NewLabel("")
		l.TextStyle = fyne.TextStyle{Bold: true}
		return l
	}
	cw.table.UpdateHeader = func(id widget.TableCellID, obj fyne.CanvasObject) {
		if id.Col >= 0 && id.Col < len(clientColumns) {
			obj.(*widget.Label).SetText(clientColumns[id.Col].Title)
		}
	}
	for i, c := range clientColumns {
		cw.table.SetColumnWidth(i, c.Width)
	}
	cw.table.OnSelected = func(id widget.TableCellID) {
		cw.table.UnselectAll()
		cw.editClient(id.Row)
	}

	saveBtn := widget.NewButton("Сохранить…", cw.saveAs)
	closeBtn := widget.NewButton("Закрыть", func() {
		u.clientsOpen = false
		w.Hide()
	})
	buttons := []fyne.CanvasObject{cw.refreshBtn, saveBtn}
	if !isMobile() {
		buttons = append(buttons, widget.NewButton("Папка отчётов", func() {
			if u.cb.ReportsDir == nil {
				return
			}
			if err := platform.OpenFile(u.cb.ReportsDir()); err != nil {
				dialog.ShowError(err, w)
			}
		}))
	}
	buttons = append(buttons, layout.NewSpacer(), closeBtn)

	hint := widget.NewLabel("Нажмите на строку, чтобы переименовать клиента, задать свой порог «нет писем» или отключить отслеживание.")
	hint.Wrapping = fyne.TextWrapWord
	hint.TextStyle = fyne.TextStyle{Italic: true}

	top := container.NewVBox(cw.header, container.NewHBox(cw.onlyProblems), cw.busy)
	bottom := container.NewVBox(hint, buttonRow(buttons...))
	w.SetContent(container.NewPadded(container.NewBorder(top, bottom, nil, nil, cw.table)))
	w.Resize(fyne.NewSize(1080, 620))
	w.CenterOnScreen()
	w.SetCloseIntercept(func() {
		u.clientsOpen = false
		w.Hide()
	})
	u.mu.Lock()
	busy := u.clientsBusy
	u.mu.Unlock()
	cw.setBusy(busy)
	return cw
}

func (cw *clientsWindow) setBusy(busy bool) {
	cw.mu.Lock()
	cw.isBus = busy
	cw.mu.Unlock()
	if busy {
		cw.refreshBtn.Disable()
		cw.busy.Show()
		cw.busy.Start()
		cw.refreshBtn.SetText("Чтение почты…")
		return
	}
	cw.busy.Stop()
	cw.busy.Hide()
	cw.refreshBtn.Enable()
	cw.refreshBtn.SetText("Обновить сейчас")
}

// setTable shows a new table. It must run on the Fyne goroutine.
func (cw *clientsWindow) setTable(t *clients.Table) {
	cw.mu.Lock()
	cw.data = t
	cw.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "Таблица на %s.  Ошибки бэкапа за %s: %d.  Нет писем дольше %s: %d.  В порядке: %d.  Не отслеживаются: %d.",
		checker.FormatTime(t.GeneratedAt), clients.FormatSilence(t.ErrorWindow), t.Failed,
		clients.FormatSilence(t.SilenceLimit), t.Silent, t.OK, t.Untracked)
	if t.UpdateError != "" {
		fmt.Fprintf(&b, "\nПочту прочитать не удалось: %s. Показаны данные на %s.", t.UpdateError, checker.FormatTime(t.LastCollected))
	}
	if len(t.NewClients) > 0 {
		fmt.Fprintf(&b, "\nНовые клиенты: %s.", strings.Join(t.NewClients, ", "))
	}
	if len(t.Rows) == 0 {
		b.WriteString("\nКлиентов пока нет: список заполняется после чтения почты.")
	} else if !t.HasProblems() {
		b.WriteString("\nПроблем нет.")
	}
	cw.header.SetText(b.String())
	if cw.onlyProblems.Checked && !t.HasProblems() {
		cw.onlyProblems.SetChecked(false) // calls applyFilter
		return
	}
	cw.applyFilter()
}

func (cw *clientsWindow) applyFilter() {
	cw.mu.Lock()
	var rows []clients.Row
	if cw.data != nil {
		if cw.onlyProblems.Checked {
			rows = cw.data.Problems()
		} else {
			rows = append(rows, cw.data.Rows...)
		}
	}
	cw.rows = rows
	cw.mu.Unlock()
	cw.table.Refresh()
	cw.table.ScrollToTop()
}

func (cw *clientsWindow) cell(row, col int) (string, bool) {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	if row < 0 || row >= len(cw.rows) {
		return "", false
	}
	r := cw.rows[row]
	problem := r.HasProblem()
	switch col {
	case 0:
		return r.Name, problem
	case 1:
		mark := "✔ "
		switch {
		case !r.Tracked:
			mark = "– "
		case r.Failures > 0 && !r.Fixed:
			mark = "✖ "
		case problem:
			mark = "⚠ "
		}
		return mark + r.StatusText(), problem
	case 2:
		if r.Failures == 0 {
			return "", false
		}
		return strconv.Itoa(r.Failures), true
	case 3:
		return checker.FormatTime(r.LastFailure), false
	case 4:
		return checker.FormatTime(r.LastSuccess), false
	case 5:
		return checker.FormatTime(r.LastSeen), r.Silent && r.Tracked
	case 6:
		return r.LastFailureSubject, false
	}
	return "", false
}

// editClient opens the dialog of one client.
func (cw *clientsWindow) editClient(row int) {
	cw.mu.Lock()
	if row < 0 || row >= len(cw.rows) {
		cw.mu.Unlock()
		return
	}
	r := cw.rows[row]
	cw.mu.Unlock()
	u := cw.ui
	if u.cb.ClientInfo == nil || u.cb.EditClient == nil {
		return
	}
	info, ok := u.cb.ClientInfo(r.Key)
	if !ok {
		return
	}

	name := widget.NewEntry()
	name.SetText(info.Name)
	labels := make([]string, 0, len(trackingOptions))
	selected := trackingOptions[0].Label
	for _, o := range trackingOptions {
		labels = append(labels, o.Label)
		if o.Mode == info.Tracking {
			selected = o.Label
		}
	}
	tracking := widget.NewSelect(labels, nil)
	tracking.SetSelected(selected)
	silence := widget.NewEntry()
	if info.SilenceHours > 0 {
		silence.SetText(strconv.Itoa(info.SilenceHours))
	}
	silence.SetPlaceHolder("по умолчанию — из настроек")

	var hist strings.Builder
	fmt.Fprintf(&hist, "Ключ: %s\nПервое письмо: %s, всего писем: %d\n\nПоследние письма:\n",
		info.Key, checker.FormatTime(info.FirstSeen), info.Messages)
	for i := len(info.Events) - 1; i >= 0 && i >= len(info.Events)-15; i-- {
		ev := info.Events[i]
		mark := "•"
		switch ev.Result {
		case "success":
			mark = "✔"
		case "failure":
			mark = "✖"
		}
		fmt.Fprintf(&hist, "%s %s — %s\n", mark, checker.FormatTime(ev.Time), ev.Subject)
	}
	history := widget.NewLabel(hist.String())
	history.Wrapping = fyne.TextWrapWord
	histScroll := container.NewVScroll(history)
	histScroll.SetMinSize(fyne.NewSize(560, 220))

	form := widget.NewForm(
		widget.NewFormItem("Название", name),
		widget.NewFormItem("Отслеживание", tracking),
		widget.NewFormItem("Нет писем дольше, ч", silence),
	)

	var d dialog.Dialog
	apply := func(e clients.Edit) {
		t, err := u.cb.EditClient(info.Key, e)
		if err != nil {
			dialog.ShowError(err, cw.w)
			return
		}
		d.Hide()
		cw.setTable(t)
	}
	saveBtn := widget.NewButton("Сохранить", func() {
		hours := 0
		if s := strings.TrimSpace(silence.Text); s != "" {
			v, err := strconv.Atoi(s)
			if err != nil || v < 0 {
				dialog.ShowError(fmt.Errorf("порог должен быть целым числом часов"), cw.w)
				return
			}
			hours = v
		}
		mode := clients.TrackAuto
		for _, o := range trackingOptions {
			if o.Label == tracking.Selected {
				mode = o.Mode
			}
		}
		apply(clients.Edit{Name: name.Text, Tracking: mode, SilenceHours: hours})
	})
	saveBtn.Importance = widget.HighImportance
	deleteBtn := widget.NewButton("Удалить из списка", func() {
		dialog.ShowConfirm("Удалить клиента",
			"Клиент и его история будут удалены. Он снова появится, когда пришлёт письмо. Удалить?",
			func(yes bool) {
				if yes {
					apply(clients.Edit{Delete: true})
				}
			}, cw.w)
	})
	cancelBtn := widget.NewButton("Отмена", func() { d.Hide() })

	content := container.NewBorder(form, buttonRow(saveBtn, deleteBtn, layout.NewSpacer(), cancelBtn), nil, nil, histScroll)
	d = dialog.NewCustomWithoutButtons("Клиент: "+info.Name, content, cw.w)
	d.Resize(fyne.NewSize(640, 520))
	d.Show()
}

func (cw *clientsWindow) saveAs() {
	cw.mu.Lock()
	t := cw.data
	cw.mu.Unlock()
	if t == nil {
		return
	}
	d := dialog.NewFileSave(func(wc fyne.URIWriteCloser, err error) {
		if err != nil {
			dialog.ShowError(err, cw.w)
			return
		}
		if wc == nil {
			return
		}
		var werr error
		if strings.EqualFold(wc.URI().Extension(), ".txt") {
			werr = clients.WriteText(wc, t)
		} else {
			werr = clients.WriteCSV(wc, t)
		}
		if cerr := wc.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			dialog.ShowError(fmt.Errorf("не удалось сохранить таблицу: %w", werr), cw.w)
		}
	}, cw.w)
	d.SetFileName("clients-" + t.GeneratedAt.Local().Format("20060102-1504") + ".csv")
	d.SetFilter(storage.NewExtensionFileFilter([]string{".csv", ".txt"}))
	d.Show()
}
