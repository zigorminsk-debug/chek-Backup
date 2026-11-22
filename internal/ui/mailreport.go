package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/widget"

	"github.com/zigorminsk-debug/chek-Backup/internal/checker"
	"github.com/zigorminsk-debug/chek-Backup/internal/collector"
	"github.com/zigorminsk-debug/chek-Backup/internal/platform"
)

// periodOptions are the choices of the "Период" selector.
var periodOptions = []struct {
	Label string
	Days  int
}{
	{"Сегодня и вчера", 1},
	{"Последние 7 дней", 7},
	{"Последние 30 дней", 30},
	{"Последние 90 дней", 90},
	{"Последний год", 365},
	{"Весь ящик", 0},
}

// mailColumns are the columns of the message table.
var mailColumns = []struct {
	Title string
	Width float32
}{
	{"Дата", 130},
	{"От", 200},
	{"Тема", 320},
	{"Результат", 110},
	{"Размер", 80},
	{"Вложения", 200},
	{"Прочитано", 80},
}

// mailReportWindow is the "Сбор информации по письмам" window.
type mailReportWindow struct {
	ui *UI
	w  fyne.Window

	period       *widget.Select
	fetchBodies  *widget.Check
	onlyExpected *widget.Check

	collectBtn *widget.Button
	stopBtn    *widget.Button
	openCSV    *widget.Button
	saveAsBtn  *widget.Button

	progress *widget.ProgressBar
	stage    *widget.Label
	summary  *widget.Label
	table    *widget.Table
	tabs     *container.AppTabs

	mu     sync.Mutex
	report *collector.Report
	files  collector.Files
	rows   []collector.Message
	cancel context.CancelFunc
}

// ShowMailReport opens (or focuses) the window that collects information
// about the mailbox messages.
func (u *UI) ShowMailReport() {
	fyne.Do(func() {
		if u.mailWin == nil {
			u.mailWin = u.buildMailReportWindow()
		}
		u.mailOpen = true
		u.mailWin.w.Show()
		u.mailWin.w.RequestFocus()
	})
}

func (u *UI) buildMailReportWindow() *mailReportWindow {
	w := u.app.NewWindow("Chek Backup — информация по письмам")
	w.SetIcon(u.appIcon)
	m := &mailReportWindow{ui: u, w: w}

	labels := make([]string, 0, len(periodOptions))
	for _, p := range periodOptions {
		labels = append(labels, p.Label)
	}
	m.period = widget.NewSelect(labels, nil)
	m.period.SetSelectedIndex(1)

	m.fetchBodies = widget.NewCheck("Загружать письма (вложения, текст, распознавание по тексту)", nil)
	m.fetchBodies.SetChecked(true)
	m.onlyExpected = widget.NewCheck("Только от ожидаемых отправителей", nil)

	m.collectBtn = widget.NewButton("Собрать", m.collect)
	m.collectBtn.Importance = widget.HighImportance
	m.stopBtn = widget.NewButton("Остановить", m.stop)
	m.stopBtn.Disable()
	m.openCSV = widget.NewButton("Открыть CSV", m.openCSVFile)
	m.openCSV.Disable()
	m.saveAsBtn = widget.NewButton("Сохранить как…", m.saveAs)
	m.saveAsBtn.Disable()
	folderBtn := widget.NewButton("Папка отчётов", m.openFolder)
	closeBtn := widget.NewButton("Закрыть", func() {
		u.mailOpen = false
		w.Hide()
	})

	m.progress = widget.NewProgressBar()
	m.progress.Hide()
	m.stage = widget.NewLabel("")
	m.stage.Wrapping = fyne.TextWrapWord

	cfg := u.Settings()
	m.summary = widget.NewLabel(fmt.Sprintf(
		"Программа войдёт в ящик %s на %s (папка %s) по логину и паролю из настроек и соберёт сведения о письмах "+
			"за выбранный период: отправитель, получатели, тема, дата, размер, вложения, прочитано ли письмо, "+
			"а для отчётов о бэкапе — успех или ошибка. Итоги по дням покажут дни без писем о бэкапе.\n\n"+
			"Результат сохраняется в CSV (открывается в Excel), JSON и TXT в папке отчётов. "+
			"Письма также пополняют список клиентов (окно «Клиенты»).",
		cfg.IMAP.Username, cfg.IMAP.Host, cfg.IMAP.Mailbox))
	m.summary.Wrapping = fyne.TextWrapWord

	m.table = widget.NewTable(
		func() (int, int) {
			m.mu.Lock()
			defer m.mu.Unlock()
			return len(m.rows), len(mailColumns)
		},
		func() fyne.CanvasObject {
			l := widget.NewLabel("")
			l.Truncation = fyne.TextTruncateEllipsis
			return l
		},
		func(id widget.TableCellID, obj fyne.CanvasObject) {
			obj.(*widget.Label).SetText(m.cell(id.Row, id.Col))
		},
	)
	m.table.ShowHeaderRow = true
	m.table.CreateHeader = func() fyne.CanvasObject {
		l := widget.NewLabel("")
		l.TextStyle = fyne.TextStyle{Bold: true}
		return l
	}
	m.table.UpdateHeader = func(id widget.TableCellID, obj fyne.CanvasObject) {
		if id.Col >= 0 && id.Col < len(mailColumns) {
			obj.(*widget.Label).SetText(mailColumns[id.Col].Title)
		}
	}
	for i, c := range mailColumns {
		m.table.SetColumnWidth(i, c.Width)
	}
	m.table.OnSelected = func(id widget.TableCellID) {
		m.showMessage(id.Row)
		m.table.UnselectAll()
	}

	m.tabs = container.NewAppTabs(
		container.NewTabItem("Сводка", container.NewVScroll(container.NewPadded(m.summary))),
		container.NewTabItem("Письма", m.table),
	)

	options := widget.NewForm(
		widget.NewFormItem("Период", m.period),
		widget.NewFormItem("", m.fetchBodies),
		widget.NewFormItem("", m.onlyExpected),
	)
	top := container.NewVBox(
		options,
		mailButtons(m, folderBtn),
		m.progress,
		m.stage,
	)
	content := container.NewBorder(top, buttonRow(layout.NewSpacer(), closeBtn), nil, nil, m.tabs)
	w.SetContent(container.NewPadded(content))
	w.Resize(fyne.NewSize(980, 680))
	w.CenterOnScreen()
	w.SetCloseIntercept(func() {
		u.mailOpen = false
		w.Hide()
	})
	return m
}

// mailButtons returns the action buttons; files cannot be opened with an
// external program on Android, so only "save as" is offered there.
func mailButtons(m *mailReportWindow, folderBtn *widget.Button) *fyne.Container {
	if isMobile() {
		return buttonRow(m.collectBtn, m.stopBtn, m.saveAsBtn)
	}
	return container.NewHBox(m.collectBtn, m.stopBtn, layout.NewSpacer(), m.openCSV, m.saveAsBtn, folderBtn)
}

// cell returns the text of one table cell.
func (m *mailReportWindow) cell(row, col int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if row < 0 || row >= len(m.rows) {
		return ""
	}
	msg := m.rows[row]
	switch col {
	case 0:
		return checker.FormatTime(msg.Time())
	case 1:
		return strings.Join(msg.From, ", ")
	case 2:
		return msg.Subject
	case 3:
		switch msg.Class {
		case "success":
			return "✔ успех"
		case "failure":
			return "✖ ошибка"
		case "unknown":
			return "? не распознано"
		}
		return ""
	case 4:
		return collector.FormatSize(msg.Size)
	case 5:
		if !msg.BodyLoaded {
			return "—"
		}
		if len(msg.Attachments) == 0 {
			return "нет"
		}
		return fmt.Sprintf("%d: %s", len(msg.Attachments), msg.AttachmentNames())
	case 6:
		if msg.Seen {
			return "да"
		}
		return "нет"
	}
	return ""
}

func (m *mailReportWindow) options() collector.Options {
	days := 7
	if idx := m.period.SelectedIndex(); idx >= 0 && idx < len(periodOptions) {
		days = periodOptions[idx].Days
	}
	opt := collector.Days(days, time.Now())
	opt.FetchBodies = m.fetchBodies.Checked
	opt.OnlyExpected = m.onlyExpected.Checked
	return opt
}

func (m *mailReportWindow) setBusy(busy bool) {
	if busy {
		m.collectBtn.Disable()
		m.stopBtn.Enable()
		m.period.Disable()
		m.fetchBodies.Disable()
		m.onlyExpected.Disable()
		m.progress.SetValue(0)
		m.progress.Show()
		return
	}
	m.collectBtn.Enable()
	m.stopBtn.Disable()
	m.period.Enable()
	m.fetchBodies.Enable()
	m.onlyExpected.Enable()
	m.progress.Hide()
}

func (m *mailReportWindow) collect() {
	if m.ui.cb.CollectMail == nil {
		return
	}
	opt := m.options()
	opt.Progress = func(stage string, done, total int) {
		fyne.Do(func() {
			if total > 0 {
				m.progress.SetValue(float64(done) / float64(total))
				m.stage.SetText(fmt.Sprintf("%s: %d из %d", stage, done, total))
				return
			}
			m.stage.SetText(stage + "…")
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.cancel = cancel
	m.mu.Unlock()
	m.setBusy(true)
	m.stage.SetText("Вход в почтовый ящик…")

	go func() {
		defer cancel()
		rep, files, err := m.ui.cb.CollectMail(ctx, opt)
		fyne.Do(func() {
			m.mu.Lock()
			m.cancel = nil
			m.mu.Unlock()
			m.setBusy(false)
			if rep != nil && (err == nil || len(rep.Messages) > 0) {
				m.show(rep, files)
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					m.stage.SetText("Сбор остановлен. Показаны письма, обработанные до остановки.")
				} else {
					m.stage.SetText("Ошибка: " + err.Error())
					dialog.ShowError(err, m.w)
				}
				return
			}
			saved := nonEmptyPaths(files.CSV, files.JSON, files.Text)
			if len(saved) > 0 {
				m.stage.SetText("Готово. Отчёт сохранён: " + strings.Join(saved, ", "))
			} else {
				m.stage.SetText("Готово.")
			}
		})
	}()
}

func (m *mailReportWindow) stop() {
	m.mu.Lock()
	cancel := m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		m.stage.SetText("Остановка…")
	}
}

// show displays a finished report. It must run on the Fyne goroutine.
func (m *mailReportWindow) show(rep *collector.Report, files collector.Files) {
	m.mu.Lock()
	m.report = rep
	m.files = files
	m.rows = append([]collector.Message(nil), rep.Messages...)
	m.mu.Unlock()

	m.summary.SetText(rep.Text())
	m.table.Refresh()
	m.table.ScrollToTop()
	m.tabs.Items[1].Text = fmt.Sprintf("Письма (%d)", len(rep.Messages))
	m.tabs.Refresh()
	if files.CSV != "" {
		m.openCSV.Enable()
	} else {
		m.openCSV.Disable()
	}
	m.saveAsBtn.Enable()
}

// showMessage opens a dialog with the details of one message.
func (m *mailReportWindow) showMessage(row int) {
	m.mu.Lock()
	if row < 0 || row >= len(m.rows) {
		m.mu.Unlock()
		return
	}
	msg := m.rows[row]
	m.mu.Unlock()

	var b strings.Builder
	fmt.Fprintf(&b, "Дата: %s\n", checker.FormatTime(msg.Date))
	if !msg.Received.IsZero() {
		fmt.Fprintf(&b, "Получено сервером: %s\n", checker.FormatTime(msg.Received))
	}
	fmt.Fprintf(&b, "От: %s\n", strings.Join(msg.From, ", "))
	if len(msg.To) > 0 {
		fmt.Fprintf(&b, "Кому: %s\n", strings.Join(msg.To, ", "))
	}
	if len(msg.Cc) > 0 {
		fmt.Fprintf(&b, "Копия: %s\n", strings.Join(msg.Cc, ", "))
	}
	fmt.Fprintf(&b, "Тема: %s\n", msg.Subject)
	fmt.Fprintf(&b, "Размер: %s, прочитано: %v\n", collector.FormatSize(msg.Size), yesNoRu(msg.Seen))
	if msg.Class != "" {
		fmt.Fprintf(&b, "Результат бэкапа: %s", collector.ClassLabel(msg.Class))
		if msg.Rule != "" {
			fmt.Fprintf(&b, " (правило — %s)", msg.Rule)
		}
		b.WriteString("\n")
	} else if !msg.Expected {
		b.WriteString("Не от ожидаемого отправителя — не считается отчётом о бэкапе\n")
	}
	if msg.Ignored {
		b.WriteString("Письмо подпадает под правило «Игнорировать»\n")
	}
	if len(msg.Attachments) > 0 {
		fmt.Fprintf(&b, "Вложения: %s\n", msg.AttachmentNames())
	}
	if msg.Error != "" {
		fmt.Fprintf(&b, "Не удалось загрузить письмо: %s\n", msg.Error)
	}
	if msg.Snippet != "" {
		fmt.Fprintf(&b, "\n%s\n", msg.Snippet)
	}

	text := widget.NewLabel(b.String())
	text.Wrapping = fyne.TextWrapWord
	scroll := container.NewVScroll(text)
	scroll.SetMinSize(fyne.NewSize(620, 320))
	d := dialog.NewCustom("Письмо", "Закрыть", scroll, m.w)
	d.Show()
}

func (m *mailReportWindow) openCSVFile() {
	m.mu.Lock()
	path := m.files.CSV
	m.mu.Unlock()
	if path == "" {
		return
	}
	if err := platform.OpenFile(path); err != nil {
		dialog.ShowError(fmt.Errorf("не удалось открыть %s: %w", path, err), m.w)
	}
}

func (m *mailReportWindow) openFolder() {
	if m.ui.cb.ReportsDir == nil {
		return
	}
	dir := m.ui.cb.ReportsDir()
	if dir == "" {
		return
	}
	if err := platform.OpenFile(dir); err != nil {
		dialog.ShowError(fmt.Errorf("не удалось открыть папку %s: %w", dir, err), m.w)
	}
}

// saveAs exports the current report to a file chosen by the user. The format
// follows the extension: .csv, .json or .txt.
func (m *mailReportWindow) saveAs() {
	m.mu.Lock()
	rep := m.report
	m.mu.Unlock()
	if rep == nil {
		return
	}
	d := dialog.NewFileSave(func(wc fyne.URIWriteCloser, err error) {
		if err != nil {
			dialog.ShowError(err, m.w)
			return
		}
		if wc == nil {
			return // cancelled
		}
		write := collector.WriterFor(wc.URI().Path())
		werr := write(wc, rep)
		if cerr := wc.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			dialog.ShowError(fmt.Errorf("не удалось сохранить отчёт: %w", werr), m.w)
			return
		}
		m.stage.SetText("Отчёт сохранён: " + wc.URI().Path())
	}, m.w)
	d.SetFileName("mail-" + rep.CollectedAt.Local().Format("20060102-150405") + ".csv")
	d.SetFilter(storage.NewExtensionFileFilter([]string{".csv", ".json", ".txt"}))
	d.Resize(fyne.NewSize(820, 560))
	d.Show()
}

func nonEmptyPaths(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func yesNoRu(b bool) string {
	if b {
		return "да"
	}
	return "нет"
}
