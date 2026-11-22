package collector

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ClassLabel returns the Russian name of a message class.
func ClassLabel(class string) string {
	switch class {
	case "success":
		return "успех"
	case "failure":
		return "ошибка"
	case "unknown":
		return "не распознано"
	default:
		return ""
	}
}

// FormatSize renders a byte count as Б, КБ, МБ or ГБ.
func FormatSize(n int64) string {
	const unit = 1024
	switch {
	case n < unit:
		return fmt.Sprintf("%d Б", n)
	case n < unit*unit:
		return fmt.Sprintf("%.1f КБ", float64(n)/unit)
	case n < unit*unit*unit:
		return fmt.Sprintf("%.1f МБ", float64(n)/(unit*unit))
	default:
		return fmt.Sprintf("%.2f ГБ", float64(n)/(unit*unit*unit))
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("02.01.2006 15:04")
}

func formatDay(key string) string {
	if d, err := time.Parse("2006-01-02", key); err == nil {
		return d.Format("02.01.2006")
	}
	return key
}

// AttachmentNames returns the attachment names joined with ", ".
func (m Message) AttachmentNames() string {
	names := make([]string, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		name := a.Name
		if name == "" {
			name = "(" + a.ContentType + ")"
		}
		names = append(names, fmt.Sprintf("%s (%s)", name, FormatSize(a.Size)))
	}
	return strings.Join(names, ", ")
}

// csvHeader lists the columns of the CSV export.
var csvHeader = []string{
	"Дата", "Получено сервером", "От", "Кому", "Копия", "Тема", "Результат", "Правило",
	"Размер, байт", "Прочитано", "Вложений", "Вложения", "Ожидаемый отправитель",
	"Игнорируется", "UID", "Message-ID", "Фрагмент текста", "Ошибка загрузки",
}

// WriteCSV writes the messages as CSV for Excel: UTF-8 with a BOM and ";" as
// the separator, which is what Excel expects with Russian regional settings.
func WriteCSV(w io.Writer, rep *Report) error {
	if _, err := io.WriteString(w, "\ufeff"); err != nil {
		return err
	}
	cw := csv.NewWriter(w)
	cw.Comma = ';'
	cw.UseCRLF = true
	if err := cw.Write(csvHeader); err != nil {
		return err
	}
	for _, m := range rep.Messages {
		row := []string{
			formatTime(m.Date),
			formatTime(m.Received),
			strings.Join(m.From, ", "),
			strings.Join(m.To, ", "),
			strings.Join(m.Cc, ", "),
			m.Subject,
			ClassLabel(m.Class),
			m.Rule,
			strconv.FormatInt(m.Size, 10),
			yesNo(m.Seen),
			strconv.Itoa(len(m.Attachments)),
			m.AttachmentNames(),
			yesNo(m.Expected),
			yesNo(m.Ignored),
			strconv.FormatUint(uint64(m.UID), 10),
			m.MessageID,
			m.Snippet,
			m.Error,
		}
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

func yesNo(b bool) string {
	if b {
		return "да"
	}
	return "нет"
}

// WriteJSON writes the complete report as indented JSON.
func WriteJSON(w io.Writer, rep *Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(rep)
}

// WriteText writes the human readable summary.
func WriteText(w io.Writer, rep *Report) error {
	_, err := io.WriteString(w, rep.Text())
	return err
}

// Text returns a human readable Russian summary of the report.
func (rep *Report) Text() string {
	if rep == nil {
		return ""
	}
	var b strings.Builder
	s := rep.Summary
	fmt.Fprintf(&b, "Информация по письмам ящика %s (%s, папка %s)\n", rep.Account, rep.Host, rep.Mailbox)
	if rep.Since.IsZero() {
		fmt.Fprintf(&b, "Период: все письма по %s\n", formatTime(rep.Until))
	} else {
		fmt.Fprintf(&b, "Период: с %s по %s\n", formatTime(rep.Since), formatTime(rep.Until))
	}
	fmt.Fprintf(&b, "Собрано: %s за %s\n", formatTime(rep.CollectedAt), rep.Duration.Round(100*time.Millisecond))
	if rep.MailboxTotal >= 0 {
		fmt.Fprintf(&b, "Всего писем в папке: %d\n", rep.MailboxTotal)
	}
	b.WriteString("\n")

	fmt.Fprintf(&b, "Писем за период: %d (непрочитанных: %d, с вложениями: %d, объём: %s)\n",
		s.Total, s.Unread, s.WithAttachments, FormatSize(s.TotalSize))
	senders := "любой отправитель"
	if len(rep.ExpectedSenders) > 0 {
		senders = strings.Join(rep.ExpectedSenders, ", ")
	}
	fmt.Fprintf(&b, "От ожидаемых отправителей (%s): %d\n", senders, s.Expected)
	fmt.Fprintf(&b, "Отчётов о бэкапе: %d — успешных: %d, с ошибкой: %d, не распознано: %d",
		s.Reports, s.Success, s.Failure, s.Unknown)
	if s.Ignored > 0 {
		fmt.Fprintf(&b, ", проигнорировано по правилам: %d", s.Ignored)
	}
	b.WriteString("\n")
	if s.LastSuccess != nil {
		fmt.Fprintf(&b, "Последний успешный бэкап: %s — «%s»\n", formatTime(s.LastSuccess.Time()), s.LastSuccess.Subject)
	} else {
		b.WriteString("Последний успешный бэкап: за период не найден\n")
	}
	if s.LastFailure != nil {
		fmt.Fprintf(&b, "Последняя ошибка бэкапа: %s — «%s»\n", formatTime(s.LastFailure.Time()), s.LastFailure.Subject)
	}
	if len(s.DaysWithoutReports) > 0 {
		fmt.Fprintf(&b, "Дни без писем о бэкапе (%d): %s\n", len(s.DaysWithoutReports), joinDays(s.DaysWithoutReports, 31))
	} else if len(rep.Days) > 0 {
		b.WriteString("Дни без писем о бэкапе: нет\n")
	}
	if len(s.DaysWithFailures) > 0 {
		fmt.Fprintf(&b, "Дни с ошибками бэкапа (%d): %s\n", len(s.DaysWithFailures), joinDays(s.DaysWithFailures, 31))
	}

	if len(rep.Senders) > 0 {
		b.WriteString("\nОтправители:\n")
		for i, st := range rep.Senders {
			if i == 20 {
				fmt.Fprintf(&b, "  … и ещё %d\n", len(rep.Senders)-i)
				break
			}
			name := st.Address
			if st.Name != "" {
				name = fmt.Sprintf("%s <%s>", st.Name, st.Address)
			}
			fmt.Fprintf(&b, "  %s — писем: %d, объём: %s, последнее: %s\n", name, st.Count, FormatSize(st.Size), formatTime(st.Last))
		}
	}

	if len(rep.Days) > 0 {
		b.WriteString("\nПо дням (новые сверху):\n")
		shown := 0
		for i := len(rep.Days) - 1; i >= 0; i-- {
			d := rep.Days[i]
			if shown == 62 {
				fmt.Fprintf(&b, "  … ещё %d дн. — см. CSV/JSON\n", i+1)
				break
			}
			shown++
			state := ""
			switch {
			case d.Failure > 0:
				state = " — ОШИБКА"
			case d.Success > 0:
				state = " — ОК"
			case d.Reports > 0:
				state = " — не распознано"
			case d.Complete:
				state = " — НЕТ ПИСЬМА О БЭКАПЕ"
			}
			fmt.Fprintf(&b, "  %s: писем %d, о бэкапе %d (успех %d, ошибка %d, ?%d)%s\n",
				formatDay(d.Date), d.Total, d.Reports, d.Success, d.Failure, d.Unknown, state)
		}
	}

	if len(rep.Notes) > 0 {
		b.WriteString("\nЗамечания:\n")
		for _, n := range rep.Notes {
			fmt.Fprintf(&b, "  • %s\n", n)
		}
	}
	return b.String()
}

func joinDays(days []string, max int) string {
	out := make([]string, 0, len(days))
	for i, d := range days {
		if i == max {
			out = append(out, fmt.Sprintf("… и ещё %d", len(days)-i))
			break
		}
		out = append(out, formatDay(d))
	}
	return strings.Join(out, ", ")
}

// Files are the paths written by Save.
type Files struct {
	CSV  string
	JSON string
	Text string
}

// Save writes the report as CSV, JSON and text into dir. The file names start
// with "mail-" followed by the collection time.
func Save(dir string, rep *Report) (Files, error) {
	var files Files
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return files, err
	}
	base := filepath.Join(dir, "mail-"+rep.CollectedAt.Local().Format("20060102-150405"))
	files.CSV = base + ".csv"
	files.JSON = base + ".json"
	files.Text = base + ".txt"
	for path, write := range map[string]func(io.Writer, *Report) error{
		files.CSV:  WriteCSV,
		files.JSON: WriteJSON,
		files.Text: WriteText,
	} {
		if err := writeFile(path, rep, write); err != nil {
			return files, err
		}
	}
	return files, nil
}

// SaveAs writes the report to path; the format is chosen by the extension
// (.csv, .json, anything else is text).
func SaveAs(path string, rep *Report) error {
	return writeFile(path, rep, WriterFor(path))
}

// WriterFor returns the export function that matches the file extension.
func WriterFor(path string) func(io.Writer, *Report) error {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".csv":
		return WriteCSV
	case ".json":
		return WriteJSON
	default:
		return WriteText
	}
}

func writeFile(path string, rep *Report, write func(io.Writer, *Report) error) error {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := write(f, rep); err != nil {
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
