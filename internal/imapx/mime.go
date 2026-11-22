package imapx

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"regexp"
	"strings"
	"time"
)

// parseInternalDate parses the IMAP INTERNALDATE format,
// for example "16-Nov-2026 09:30:00 +0300".
func parseInternalDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	layouts := []string{
		"2-Jan-2006 15:04:05 -0700",
		"_2-Jan-2006 15:04:05 -0700",
		"02-Jan-2006 15:04:05 -0700",
	}
	var lastErr error
	for _, layout := range layouts {
		t, err := time.Parse(layout, s)
		if err == nil {
			return t, nil
		}
		lastErr = err
	}
	return time.Time{}, lastErr
}

// parseMailDate parses an RFC 5322 date header as found inside an ENVELOPE.
func parseMailDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("imapx: пустая дата")
	}
	if t, err := mail.ParseDate(s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("imapx: не удалось разобрать дату %q", s)
}

const (
	maxBodyBytes  = 256 << 10 // extracted text is truncated at 256 KiB
	maxPartDepth  = 8
	maxParts      = 64
	maxTextAttach = 512 << 10 // single part is read up to 512 KiB
)

var htmlTagRe = regexp.MustCompile(`(?s)<(script|style)[^>]*>.*?</(script|style)>|<[^>]*>`)

// TextBody extracts a readable plain text representation of a raw RFC 822
// message. HTML alternatives are converted to text on a best effort basis.
func TextBody(raw []byte) string {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	var sb strings.Builder
	walkParts(textproto.MIMEHeader(msg.Header), msg.Body, 0, &sb)
	return strings.TrimSpace(sb.String())
}

// SubjectFromRaw returns the decoded Subject header of a raw message.
func SubjectFromRaw(raw []byte) string {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return ""
	}
	return DecodeHeader(msg.Header.Get("Subject"))
}

func walkParts(h textproto.MIMEHeader, r io.Reader, depth int, sb *strings.Builder) {
	if depth > maxPartDepth || sb.Len() > maxBodyBytes {
		return
	}
	ctype := h.Get("Content-Type")
	mediaType := "text/plain"
	params := map[string]string{}
	if ctype != "" {
		mt, p, err := mime.ParseMediaType(ctype)
		if err == nil {
			mediaType = strings.ToLower(mt)
			params = p
		}
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return
		}
		mr := multipart.NewReader(r, boundary)
		for i := 0; i < maxParts; i++ {
			part, err := mr.NextPart()
			if err != nil {
				return
			}
			walkParts(part.Header, part, depth+1, sb)
			if sb.Len() > maxBodyBytes {
				return
			}
		}
		return
	}
	if mediaType != "text/plain" && mediaType != "text/html" {
		return
	}
	body := decodeTransferEncoding(h.Get("Content-Transfer-Encoding"), r)
	text := Decode(params["charset"], body)
	if mediaType == "text/html" {
		text = normalizeHTML(text)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if sb.Len() > 0 {
		sb.WriteString("\n")
	}
	sb.WriteString(text)
}

func decodeTransferEncoding(encoding string, r io.Reader) []byte {
	enc := strings.ToLower(strings.TrimSpace(encoding))
	var reader io.Reader = r
	switch enc {
	case "base64":
		reader = base64.NewDecoder(base64.StdEncoding, &whitespaceStripper{r: r})
	case "quoted-printable":
		reader = quotedprintable.NewReader(r)
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxTextAttach))
	if err != nil && len(data) == 0 {
		return nil
	}
	return data
}

// whitespaceStripper removes CR/LF so that base64 bodies split over lines
// decode correctly even when they contain unexpected padding.
type whitespaceStripper struct {
	r   io.Reader
	buf []byte
}

func (w *whitespaceStripper) Read(p []byte) (int, error) {
	if len(w.buf) == 0 {
		tmp := make([]byte, 4096)
		n, err := w.r.Read(tmp)
		if n == 0 {
			return 0, err
		}
		for _, c := range tmp[:n] {
			if c == '\r' || c == '\n' || c == ' ' || c == '\t' {
				continue
			}
			w.buf = append(w.buf, c)
		}
		if err != nil && len(w.buf) == 0 {
			return 0, err
		}
	}
	n := copy(p, w.buf)
	w.buf = w.buf[n:]
	return n, nil
}

func normalizeHTML(s string) string {
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

// Attachment describes one file attached to a message.
type Attachment struct {
	// Name is the decoded file name (may be empty for unnamed parts).
	Name string `json:"name"`
	// ContentType is the media type, for example "application/pdf".
	ContentType string `json:"contentType"`
	// Size is the decoded size in bytes. When the message was truncated
	// while downloading, the size is a lower bound.
	Size int64 `json:"size"`
}

// MessageDetails is the information extracted from a raw RFC 822 message.
type MessageDetails struct {
	Subject     string
	Text        string
	Attachments []Attachment
}

// maxAttachmentScan caps how many bytes of a single attachment are decoded
// to measure its size.
const maxAttachmentScan = 64 << 20

// Analyze extracts the subject, the readable text and the list of attachments
// from a raw message.
func Analyze(raw []byte) MessageDetails {
	var d MessageDetails
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return d
	}
	d.Subject = DecodeHeader(msg.Header.Get("Subject"))
	d.Text = TextBody(raw)
	walkAttachments(textproto.MIMEHeader(msg.Header), msg.Body, 0, &d.Attachments)
	return d
}

// Attachments lists the files attached to a raw message.
func Attachments(raw []byte) []Attachment {
	return Analyze(raw).Attachments
}

func walkAttachments(h textproto.MIMEHeader, r io.Reader, depth int, out *[]Attachment) {
	if depth > maxPartDepth || len(*out) >= maxParts {
		return
	}
	mediaType := "text/plain"
	params := map[string]string{}
	if ctype := h.Get("Content-Type"); ctype != "" {
		if mt, p, err := mime.ParseMediaType(ctype); err == nil {
			mediaType = strings.ToLower(mt)
			params = p
		}
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return
		}
		mr := multipart.NewReader(r, boundary)
		for i := 0; i < maxParts; i++ {
			part, err := mr.NextPart()
			if err != nil {
				return
			}
			walkAttachments(part.Header, part, depth+1, out)
		}
		return
	}
	if depth == 0 {
		// A single part message is the body itself, not an attachment,
		// unless it is explicitly marked as one.
		if disp, _, err := mime.ParseMediaType(h.Get("Content-Disposition")); err != nil || !strings.EqualFold(disp, "attachment") {
			return
		}
	}
	name := attachmentName(h, params)
	disposition := ""
	if disp, _, err := mime.ParseMediaType(h.Get("Content-Disposition")); err == nil {
		disposition = strings.ToLower(disp)
	}
	if disposition != "attachment" && name == "" {
		// Inline body parts: text alternatives, unnamed inline images.
		return
	}
	*out = append(*out, Attachment{
		Name:        name,
		ContentType: mediaType,
		Size:        decodedSize(h.Get("Content-Transfer-Encoding"), r),
	})
}

// attachmentName returns the decoded file name of a MIME part, looking at
// Content-Disposition first and at the legacy Content-Type "name" second.
func attachmentName(h textproto.MIMEHeader, ctParams map[string]string) string {
	if _, p, err := mime.ParseMediaType(h.Get("Content-Disposition")); err == nil {
		if n := strings.TrimSpace(p["filename"]); n != "" {
			return DecodeHeader(n)
		}
	}
	if n := strings.TrimSpace(ctParams["name"]); n != "" {
		return DecodeHeader(n)
	}
	return ""
}

func decodedSize(encoding string, r io.Reader) int64 {
	var reader io.Reader = r
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		reader = base64.NewDecoder(base64.StdEncoding, &whitespaceStripper{r: r})
	case "quoted-printable":
		reader = quotedprintable.NewReader(r)
	}
	n, _ := io.Copy(io.Discard, io.LimitReader(reader, maxAttachmentScan))
	return n
}
