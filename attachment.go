package main

// Attachments for Claude to read: text pulled out of documents (PDF, Word, Excel, PowerPoint, calendar, HTML, a
// forwarded email), images passed on to be seen. What a file is comes from its first bytes before its label: mail
// labels PDFs application/octet-stream or even application/zip. Every format here is parsed from bytes an outsider
// chose, so each parser runs under limits: decompressed size for zips, pixel count for images, and a recover for
// the PDF reader, which panics on some broken files.

import (
	"archive/zip"
	"bytes"
	"context"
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
	"os"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"runtime/debug"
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

// pdfChildArg, as the only argument, makes the binary the PDF reader (main.go): a PDF in on stdin, its text out on
// stdout.
const pdfChildArg = "pdf-text"

const pdfChildMemory = 64 << 20 // the reader process's limit: what it holds past this, it exits

var pdfTimeout = 20 * time.Second

var errPDF = errors.New("the PDF couldn't be read: its structure is something this PDF reader doesn't handle")

// pdfMu lets one PDF be read at a time: each reader process may take up to pdfChildMemory.
var pdfMu sync.Mutex

// pdfText reads a PDF in a process of its own. The reader can loop forever (a page tree that claims trillions of pages),
// recurse until the stack overflows, or inflate a stream without limit, none of which recover can catch: here they
// end that process, by the time limit, its own memory watchdog, or the kernel (which kills it first, by its
// oom_score_adj), and the server carries on. The process gets no environment, so not the IMAP password.
func pdfText(data []byte) (string, error) {
	pdfMu.Lock()
	defer pdfMu.Unlock()
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), pdfTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, pdfChildArg)
	cmd.Env = []string{}
	cmd.Stdin = bytes.NewReader(data)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return "", errors.New("the PDF took too long to read, so it isn't read here")
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		// The reader's own error, one of the fixed messages readPDF returns.
		return "", errors.New(strings.TrimSpace(stderr.String()))
	case err != nil:
		return "", errors.New("the PDF is too large or complex to read here")
	}
	return out.String(), nil
}

// pdfChild is the reader process: it reads the PDF on stdin and writes its text to stdout, or one of readPDF's errors
// to stderr with exit code 1. Any other end (out of memory, a stack overflow, a kill) is a different exit.
func pdfChild() {
	// Where the container runs short of memory, this process is the one the kernel kills. Best effort: Linux only.
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)
	debug.SetMaxStack(16 << 20)
	debug.SetMemoryLimit(pdfChildMemory / 2)
	go func() {
		for {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			if ms.Sys-ms.HeapReleased > pdfChildMemory {
				os.Exit(3)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxMessageBytes))
	if err != nil {
		os.Exit(3)
	}
	text, err := readPDF(data)
	if err != nil {
		fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}
	_, _ = os.Stdout.WriteString(text)
	os.Exit(0)
}

// readPDF reads the text layer page by page. The reader panics on some malformed files: that is an error here. Its
// error messages can quote the file's bytes, so they aren't passed on.
func readPDF(data []byte) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			text, err = "", errPDF
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", errPDF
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
			return "", errPDF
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

// Errors that reach Claude never quote the document: a parser's message, or a part's name, is text the sender chose.
var (
	errMalformed = errors.New("the document is malformed, so it isn't read")
	errMissing   = errors.New("the document is missing a part it needs, so it isn't read")
	errTooBig    = fmt.Errorf("the document inflates to more than %d MB, so it isn't read", maxExtractBytes>>20)
)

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
				return nil, errTooBig
			}
			return b, nil
		}
	}
	return nil, errMissing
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
			return "", errMalformed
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
		return "", errMalformed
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
		return "", errMalformed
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
			return "", errTooBig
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
		return "", errMalformed
	}
	var shared []string
	if b, err := readZipFile(zr, "xl/sharedStrings.xml"); err == nil {
		var sst struct {
			SI []struct {
				Inner []byte `xml:",innerxml"`
			} `xml:"si"`
		}
		if err := xml.Unmarshal(b, &sst); err != nil {
			return "", errMalformed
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
		return "", errMalformed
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
		return "", errMalformed
	}
	targets := map[string]string{}
	for _, r := range rels.Rel {
		t := r.Target
		if !strings.HasPrefix(t, "/") {
			t = "/xl/" + t
		}
		targets[r.ID] = path.Clean(t)
	}
	var b strings.Builder
	read := 0
	for _, sheet := range workbook.Sheets {
		target, ok := targets[sheet.ID]
		if !ok {
			continue
		}
		data, err := readZipFile(zr, target)
		if err != nil {
			return "", err
		}
		if read += len(data); read > maxExtractBytes {
			return "", errTooBig
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("## Sheet: " + sheet.Name + "\n")
		if err := sheetRows(&b, data, shared); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

// sheetRows writes a sheet to b as tab-separated rows. A few bytes of XML can stand for far more text (a cell in
// column XFD pads its row with 16,383 tabs; one long shared string can fill every cell), so the sheet is read a token
// at a time, never held whole as cells, and the text stops at maxExtractBytes.
func sheetRows(b *strings.Builder, data []byte, shared []string) error {
	d := xml.NewDecoder(bytes.NewReader(data))
	var (
		rows, fields   int    // rows begun; fields written in this row
		col            int    // the current cell's column
		typ            string // the current cell's t
		value          strings.Builder
		inValue, inStr bool // in <v>; in an inline string's <t>
		clean          = strings.NewReplacer("\t", " ", "\n", " ")
	)
	field := func(v string) {
		if fields > 0 {
			b.WriteByte('\t')
		}
		b.WriteString(v)
		fields++
	}
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errMalformed
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				if rows > 0 {
					b.WriteByte('\n')
				}
				rows, fields = rows+1, 0
			case "c":
				col, typ = -1, ""
				value.Reset()
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "r":
						col = column(a.Value)
					case "t":
						typ = a.Value
					}
				}
			case "v":
				inValue = true
			case "t":
				inStr = typ == "inlineStr"
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inValue = false
			case "t":
				inStr = false
			case "c":
				for col > fields {
					field("")
				}
				v := value.String()
				switch typ {
				case "s":
					if i, err := strconv.Atoi(v); err == nil && i >= 0 && i < len(shared) {
						v = shared[i]
					}
				case "inlineStr":
					v = strings.TrimSpace(v)
				case "b":
					v = map[string]string{"1": "TRUE", "0": "FALSE"}[v]
				}
				field(clean.Replace(v))
				if b.Len() > maxExtractBytes {
					return errTooBig
				}
			}
		case xml.CharData:
			if inValue || inStr {
				value.Write(t)
			}
		}
	}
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
	rest := text[runeOffset(text, start):]
	if rest == "" {
		return "", 0
	}
	end := runeOffset(rest, n)
	if end == len(rest) {
		return rest, 0
	}
	return rest[:end], start + n
}

// runeOffset is the byte offset of character n of s, or len(s) when s is shorter. It walks the string rather than
// converting it to []rune, which for 20 MB of text would take 80 MB.
func runeOffset(s string, n int) int {
	i := 0
	for i < len(s) && n > 0 {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
		n--
	}
	return i
}

// decodeMu lets one image be decoded at a time: decoded pixels are what could exhaust the container's memory.
var decodeMu sync.Mutex

// decodedBytes is the most memory decoding the image can take: its pixels at the size its colour model stores them
// (8 bytes for 16-bit PNG, 3 for full-resolution YCbCr JPEG), and for a progressive JPEG the coefficients the decoder
// keeps for every block, 4 bytes per pixel per component.
func decodedBytes(cfg image.Config, data []byte) int64 {
	var perPixel int64
	switch cfg.ColorModel {
	case color.GrayModel, color.AlphaModel:
		perPixel = 1
	case color.Gray16Model, color.Alpha16Model:
		perPixel = 2
	case color.YCbCrModel:
		perPixel = 3
	case color.RGBA64Model, color.NRGBA64Model:
		perPixel = 8
	default:
		perPixel = 4 // RGBA, NRGBA, CMYK
		if _, ok := cfg.ColorModel.(color.Palette); ok {
			perPixel = 1
		}
	}
	if progressiveJPEG(data) {
		components := int64(3)
		if cfg.ColorModel == color.GrayModel {
			components = 1
		} else if cfg.ColorModel == color.CMYKModel {
			components = 4
		}
		perPixel += 4 * components
	}
	return int64(cfg.Width) * int64(cfg.Height) * perPixel
}

// progressiveJPEG reports whether data is a JPEG whose frame is progressive (SOF2), by walking its marker segments.
func progressiveJPEG(data []byte) bool {
	if !bytes.HasPrefix(data, []byte("\xff\xd8")) {
		return false
	}
	for i := 2; i+4 <= len(data); {
		if data[i] != 0xff {
			return false
		}
		switch marker := data[i+1]; {
		case marker == 0xff: // fill byte
			i++
			continue
		case marker == 0xc2, marker == 0xc6, marker == 0xca, marker == 0xce:
			return true
		case marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc, marker == 0xda:
			return false // another frame type, or the scan began
		}
		i += 2 + (int(data[i+2])<<8 | int(data[i+3]))
	}
	return false
}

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
	if decodedBytes(cfg, data) > maxDecodeBytes {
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
