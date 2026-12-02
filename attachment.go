package main

// Attachments for Claude to read: text pulled out of documents (PDF, Word, Excel, PowerPoint, calendar, HTML, a
// forwarded email), images passed on to be seen. What a file is comes from its first bytes before its label: mail
// labels PDFs application/octet-stream or even application/zip. Every format here is parsed from bytes an outsider
// chose, so each parser runs under limits: decompressed size for zips, pixel count for images, and a recover for
// the PDF reader, which panics on some broken files.

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // decoders for image.Decode
	"image/jpeg"
	_ "image/png"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
	xdraw "golang.org/x/image/draw"
)

const (
	maxExtractBytes = 20 << 20 // decompressed, per document: a zip bomb stops here
	maxImageEdge    = 1568     // the longest side Claude looks at; larger is scaled down anyway
	maxPassThrough  = 3 << 20  // an image this small (and no wider than maxImageEdge) is sent as it is
	maxDecodeBytes  = 48 << 20 // the memory a decoded image may take (the container has 128 MB)
)

// sniffKind says how to read an attachment: pdf, image, docx, xlsx, pptx, email, html, text, or "" for formats
// mailbox can't read (zip archives, .doc, e-books…).
func sniffKind(name, ct string, data []byte) string {
	ext := strings.ToLower(path.Ext(name))
	switch {
	case bytes.HasPrefix(data, []byte("%PDF-")):
		return "pdf"
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")), bytes.HasPrefix(data, []byte("\xff\xd8\xff")),
		bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")),
		len(data) > 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image"
	case bytes.HasPrefix(data, []byte("PK\x03\x04")):
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return ""
		}
		for _, f := range zr.File {
			switch f.Name {
			case "word/document.xml":
				return "docx"
			case "xl/workbook.xml":
				return "xlsx"
			case "ppt/presentation.xml":
				return "pptx"
			}
		}
		return ""
	case ct == "message/rfc822" || ext == ".eml":
		return "email"
	case ct == "text/html" || ct == "application/html" || ct == "application/xhtml+xml" || ext == ".html" || ext == ".htm":
		return "html"
	case strings.HasPrefix(ct, "text/") || ct == "application/ics" || ct == "application/json" || ct == "application/xml":
		return "text"
	}
	switch ext {
	case ".txt", ".csv", ".tsv", ".ics", ".vcf", ".json", ".xml", ".md", ".log":
		return "text"
	}
	return ""
}

// extractText returns the readable text of a document of the given kind (from sniffKind), cleaned for reading.
func extractText(kind string, data []byte) (string, error) {
	var text string
	var err error
	switch kind {
	case "pdf":
		text, err = pdfText(data)
	case "docx":
		text, err = docxText(data)
	case "pptx":
		text, err = pptxText(data)
	case "xlsx":
		text, err = xlsxText(data)
	case "html":
		text = htmlToText(strings.ToValidUTF8(string(data), "�"))
	case "text":
		// RFC 5545 folds long calendar lines: a line starting with a space or tab continues the one before.
		text = strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(strings.ToValidUTF8(string(data), "�"))
	case "email":
		var m *parsedMessage
		if m, err = parseMessage(data, maxMaxChars, time.UTC); err == nil {
			text = fmt.Sprintf("From: %s\nTo: %s\nDate: %s\nSubject: %s\n\n%s", m.From, m.To, m.Date, m.Subject, m.Body)
			for _, a := range m.Attachments {
				text += fmt.Sprintf("\n[attached: %s, %s, %d KB, not readable from here]", a.Name, a.Type, a.SizeKB)
			}
		}
	default:
		return "", errors.New("this kind of file can't be read here")
	}
	if err != nil {
		return "", err
	}
	return cleanText(text), nil
}

// pdfText reads the text layer page by page. The reader panics on some malformed files: that is an error here.
func pdfText(data []byte) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			text, err = "", pdfError(fmt.Errorf("%v", r))
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", pdfError(err)
	}
	var b strings.Builder
	fonts := map[string]*pdf.Font{}
	for i := 1; i <= r.NumPage(); i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue
		}
		for _, name := range p.Fonts() {
			if _, ok := fonts[name]; !ok {
				f := p.Font(name)
				fonts[name] = &f
			}
		}
		pageText, err := p.GetPlainText(fonts)
		if err != nil {
			return "", pdfError(err)
		}
		if r.NumPage() > 1 {
			fmt.Fprintf(&b, "\n\n--- page %d ---\n", i)
		}
		b.WriteString(pageText)
		if b.Len() > maxExtractBytes {
			break
		}
	}
	if strings.TrimSpace(b.String()) == "" {
		return "", errors.New("the PDF has no text layer (most likely a scan), so it can't be read here")
	}
	return b.String(), nil
}

// pdfError words a PDF reader's failure for Claude. The reader's messages can quote raw bytes of the file, so only
// its printable start is kept.
func pdfError(err error) error {
	reason := strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(err.Error(), ""))
	reason = strings.TrimSpace(string([]rune(reason)[:min(len([]rune(reason)), 80)]))
	return fmt.Errorf("the PDF couldn't be read: its structure is something this PDF reader doesn't handle (%s)", reason)
}

// readZipFile reads one file of an Office document, refusing more than maxExtractBytes decompressed.
func readZipFile(zr *zip.Reader, name string) ([]byte, error) {
	for _, f := range zr.File {
		if f.Name == name || "/"+f.Name == name {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			b, err := io.ReadAll(io.LimitReader(rc, maxExtractBytes+1))
			if err != nil {
				return nil, err
			}
			if len(b) > maxExtractBytes {
				return nil, fmt.Errorf("%s inflates to more than %d MB, so it isn't read", name, maxExtractBytes>>20)
			}
			return b, nil
		}
	}
	return nil, fmt.Errorf("the document has no %s", name)
}

// xmlText is the text of Office XML: the contents of <t> elements, a line per paragraph <p>, tabs and breaks kept.
// Namespaces are ignored, so it serves Word (w:) and PowerPoint (a:) alike.
func xmlText(data []byte) (string, error) {
	var b strings.Builder
	d := xml.NewDecoder(bytes.NewReader(data))
	inText := 0
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return strings.TrimSpace(b.String()), nil
		}
		if err != nil {
			return "", fmt.Errorf("the document is malformed: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inText++
			case "tab":
				b.WriteString("\t")
			case "br", "cr":
				b.WriteString("\n")
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText--
			case "p":
				b.WriteString("\n")
			}
		case xml.CharData:
			if inText > 0 {
				b.Write(t)
			}
		}
	}
}

func docxText(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("the document couldn't be opened: %w", err)
	}
	b, err := readZipFile(zr, "word/document.xml")
	if err != nil {
		return "", err
	}
	return xmlText(b)
}

var slideName = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)

// pptxText is each slide's text under a "## Slide n" heading, in slide-number order.
func pptxText(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("the presentation couldn't be opened: %w", err)
	}
	var nums []int
	for _, f := range zr.File {
		if m := slideName.FindStringSubmatch(f.Name); m != nil {
			n, _ := strconv.Atoi(m[1])
			nums = append(nums, n)
		}
	}
	slices.Sort(nums)
	var parts []string
	total := 0
	for _, n := range nums {
		b, err := readZipFile(zr, fmt.Sprintf("ppt/slides/slide%d.xml", n))
		if err != nil {
			return "", err
		}
		if total += len(b); total > maxExtractBytes {
			return "", fmt.Errorf("the presentation inflates to more than %d MB, so it isn't read", maxExtractBytes>>20)
		}
		text, err := xmlText(b)
		if err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf("## Slide %d\n%s", n, text))
	}
	return strings.Join(parts, "\n\n"), nil
}

// xlsxText is each sheet, in workbook order under a "## Sheet: name" heading, as tab-separated rows. Cells keep their
// columns (an empty cell is an empty field); numbers are as stored, so dates show as Excel day numbers.
func xlsxText(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("the spreadsheet couldn't be opened: %w", err)
	}
	var shared []string
	if b, err := readZipFile(zr, "xl/sharedStrings.xml"); err == nil {
		var sst struct {
			SI []struct {
				Inner []byte `xml:",innerxml"`
			} `xml:"si"`
		}
		if err := xml.Unmarshal(b, &sst); err != nil {
			return "", fmt.Errorf("the spreadsheet is malformed: %w", err)
		}
		for _, si := range sst.SI {
			text, err := xmlText(append(append([]byte("<si>"), si.Inner...), "</si>"...))
			if err != nil {
				return "", err
			}
			shared = append(shared, text)
		}
	}
	wb, err := readZipFile(zr, "xl/workbook.xml")
	if err != nil {
		return "", err
	}
	var workbook struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
			ID   string `xml:"id,attr"` // r:id, whatever namespace r: is
		} `xml:"sheets>sheet"`
	}
	if err := xml.Unmarshal(wb, &workbook); err != nil {
		return "", fmt.Errorf("the spreadsheet is malformed: %w", err)
	}
	rb, err := readZipFile(zr, "xl/_rels/workbook.xml.rels")
	if err != nil {
		return "", err
	}
	var rels struct {
		Rel []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if err := xml.Unmarshal(rb, &rels); err != nil {
		return "", fmt.Errorf("the spreadsheet is malformed: %w", err)
	}
	targets := map[string]string{}
	for _, r := range rels.Rel {
		t := r.Target
		if !strings.HasPrefix(t, "/") {
			t = "/xl/" + t
		}
		targets[r.ID] = path.Clean(t)
	}
	var parts []string
	total := 0
	for _, s := range workbook.Sheets {
		target, ok := targets[s.ID]
		if !ok {
			continue
		}
		b, err := readZipFile(zr, target)
		if err != nil {
			return "", err
		}
		if total += len(b); total > maxExtractBytes {
			return "", fmt.Errorf("the spreadsheet inflates to more than %d MB, so it isn't read", maxExtractBytes>>20)
		}
		rows, err := sheetRows(b, shared)
		if err != nil {
			return "", err
		}
		parts = append(parts, "## Sheet: "+s.Name+"\n"+rows)
	}
	return strings.Join(parts, "\n\n"), nil
}

func sheetRows(data []byte, shared []string) (string, error) {
	var sheet struct {
		Rows []struct {
			Cells []struct {
				Ref    string `xml:"r,attr"`
				Type   string `xml:"t,attr"`
				Value  string `xml:"v"`
				Inline struct {
					XML []byte `xml:",innerxml"`
				} `xml:"is"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}
	if err := xml.Unmarshal(data, &sheet); err != nil {
		return "", fmt.Errorf("the spreadsheet is malformed: %w", err)
	}
	var lines []string
	for _, row := range sheet.Rows {
		var fields []string
		for _, c := range row.Cells {
			col := column(c.Ref)
			for col > len(fields) {
				fields = append(fields, "")
			}
			v := c.Value
			switch c.Type {
			case "s":
				if i, err := strconv.Atoi(v); err == nil && i >= 0 && i < len(shared) {
					v = shared[i]
				}
			case "inlineStr":
				v, _ = xmlText(append(append([]byte("<is>"), c.Inline.XML...), "</is>"...))
			case "b":
				v = map[string]string{"1": "TRUE", "0": "FALSE"}[v]
			}
			fields = append(fields, strings.NewReplacer("\t", " ", "\n", " ").Replace(v))
		}
		lines = append(lines, strings.Join(fields, "\t"))
	}
	return strings.Join(lines, "\n"), nil
}

// column is the 0-based column of a cell reference like "C12"; -1 (append) when there's none.
func column(ref string) int {
	n := 0
	for _, r := range ref {
		if r < 'A' || r > 'Z' {
			break
		}
		n = n*26 + int(r-'A'+1)
	}
	if n == 0 || n > 16384 {
		return -1
	}
	return n - 1
}

// cleanText makes extracted text safe and compact to read: control characters (a PDF font's unmapped glyph comes
// out as NUL) become �, so a missing character is visible rather than silently dropped; lines lose trailing spaces;
// runs of blank lines become one.
func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return '�'
		}
		return r
	}, s)
	var lines []string
	blank := 0
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			if blank++; blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		lines = append(lines, line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// pageOf returns up to n characters of text from character start, and where the next page starts (0 at the end).
func pageOf(text string, start, n int) (string, int) {
	if start >= utf8.RuneCountInString(text) {
		return "", 0
	}
	r := []rune(text)[start:]
	if len(r) <= n {
		return string(r), 0
	}
	return string(r[:n]), start + n
}

// decodeMu lets one image be decoded at a time: decoded pixels are what could exhaust the container's memory.
var decodeMu sync.Mutex

// imageForClaude returns an image as Claude can take it: as it is when it's small, else scaled down to maxImageEdge
// as a JPEG. Dimensions are read from the header first, so a decompression bomb is refused before it is decoded.
func imageForClaude(data []byte) ([]byte, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		if bytes.HasPrefix(data, []byte("RIFF")) && len(data) <= maxPassThrough {
			return data, "image/webp", nil // no WebP decoder here: small ones go as they are
		}
		return nil, "", fmt.Errorf("the image couldn't be read: %w", err)
	}
	if len(data) <= maxPassThrough && max(cfg.Width, cfg.Height) <= maxImageEdge {
		return data, "image/" + format, nil
	}
	if int64(cfg.Width)*int64(cfg.Height)*4 > maxDecodeBytes {
		return nil, "", fmt.Errorf("the image is %d×%d, too large to open here", cfg.Width, cfg.Height)
	}
	decodeMu.Lock()
	defer decodeMu.Unlock()
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("the image couldn't be read: %w", err)
	}
	w, h := cfg.Width, cfg.Height
	if long := max(w, h); long > maxImageEdge {
		w, h = max(1, w*maxImageEdge/long), max(1, h*maxImageEdge/long)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src) // JPEG has no transparency
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 85}); err != nil {
		return nil, "", err
	}
	return out.Bytes(), "image/jpeg", nil
}
