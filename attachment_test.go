package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		f.Write([]byte(body))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// minimalPDF builds a one-page PDF with a correct xref table, showing each line of text.
func minimalPDF(lines ...string) []byte {
	var content strings.Builder
	content.WriteString("BT /F1 12 Tf 72 720 Td 14 TL\n")
	for _, l := range lines {
		fmt.Fprintf(&content, "(%s) Tj T*\n", l)
	}
	content.WriteString("ET")
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", content.Len(), content.String()),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}

func pngOf(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = byte(i)
	}
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

func TestSniffKind(t *testing.T) {
	docx := zipOf(t, map[string]string{"word/document.xml": "<w:document/>"})
	for name, c := range map[string]struct {
		file, ct string
		data     []byte
		want     string
	}{
		"pdf labelled octet-stream": {"a.pdf", "application/octet-stream", []byte("%PDF-1.7 ..."), "pdf"},
		"pdf labelled zip":          {"a.pdf", "application/zip", []byte("%PDF-1.4"), "pdf"},
		"png without a name":        {"", "image/png", pngOf(2, 2), "image"},
		"jpg as octet-stream":       {"x.jpg", "application/octet-stream", []byte("\xff\xd8\xff\xe0rest"), "image"},
		"docx":                      {"cv.docx", "application/octet-stream", docx, "docx"},
		"plain zip":                 {"a.zip", "application/zip", zipOf(t, map[string]string{"a.txt": "x"}), ""},
		"ics as octet-stream":       {"invite.ics", "application/octet-stream", []byte("BEGIN:VCALENDAR"), "text"},
		"csv":                       {"a.csv", "text/csv", []byte("a,b"), "text"},
		"html":                      {"a.htm", "application/html", []byte("<p>x</p>"), "html"},
		"forwarded email":           {"", "message/rfc822", []byte("From: a@example.com\r\n\r\nx"), "email"},
		"mobi":                      {"book.mobi", "application/x-mobipocket-ebook", []byte("BOOKMOBI"), ""},
	} {
		if got := sniffKind(c.file, c.ct, c.data); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestPDFText(t *testing.T) {
	got, err := extractText("pdf", minimalPDF("Invoice number BC3FEC7", "Total $6.00"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Invoice number BC3FEC7") || !strings.Contains(got, "Total $6.00") {
		t.Fatalf("got %q", got)
	}
	if _, err := extractText("pdf", []byte("%PDF-1.4 garbage")); err == nil {
		t.Fatal("a broken PDF should be an error, not a panic or empty text")
	}
	// The reader's errors can quote bytes of the file: they reach Claude as plain, short text.
	msg := pdfError(errors.New("malformed hex string M \xac\x00\x1b" + strings.Repeat("\xff", 500))).Error()
	if strings.ContainsFunc(msg, func(r rune) bool { return r == utf8.RuneError || unicode.IsControl(r) }) || len(msg) > 200 {
		t.Fatalf("error not cleaned: %q", msg)
	}
}

func TestOfficeText(t *testing.T) {
	docx := zipOf(t, map[string]string{"word/document.xml": `<w:document xmlns:w="w"><w:body>
<w:p><w:r><w:t>Hello</w:t></w:r><w:r><w:t xml:space="preserve"> world</w:t></w:r></w:p>
<w:p><w:r><w:t>Line</w:t><w:tab/><w:t>two</w:t></w:r></w:p></w:body></w:document>`})
	if got, err := extractText("docx", docx); err != nil || got != "Hello world\nLine\ttwo" {
		t.Errorf("docx: %q %v", got, err)
	}

	pptx := zipOf(t, map[string]string{
		"ppt/presentation.xml":   "<p/>",
		"ppt/slides/slide10.xml": `<p:sld xmlns:a="a" xmlns:p="p"><a:p><a:r><a:t>Ten</a:t></a:r></a:p></p:sld>`,
		"ppt/slides/slide2.xml":  `<p:sld xmlns:a="a" xmlns:p="p"><a:p><a:r><a:t>Two</a:t></a:r></a:p></p:sld>`,
	})
	if got, err := extractText("pptx", pptx); err != nil || got != "## Slide 2\nTwo\n\n## Slide 10\nTen" {
		t.Errorf("pptx: %q %v", got, err)
	}

	xlsx := zipOf(t, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns:r="r"><sheets><sheet name="Budget" sheetId="1" r:id="rId1"/><sheet name="Notes" sheetId="2" r:id="rId2"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="rId2" Target="worksheets/sheet2.xml"/><Relationship Id="rId1" Target="/xl/worksheets/sheet1.xml"/></Relationships>`,
		"xl/sharedStrings.xml":       `<sst><si><t>Item</t></si><si><r><t>Ren</t></r><r><t>t</t></r></si></sst>`,
		"xl/worksheets/sheet1.xml":   `<worksheet><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c><c r="C1"><v>12.5</v></c></row><row r="2"><c r="A2" t="s"><v>1</v></c><c r="B2" t="inlineStr"><is><t>inline</t></is></c><c r="C2" t="b"><v>1</v></c></row></sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml":   `<worksheet><sheetData><row r="1"><c r="A1" t="str"><v>formula text</v></c></row></sheetData></worksheet>`,
	})
	want := "## Sheet: Budget\nItem\t\t12.5\nRent\tinline\tTRUE\n\n## Sheet: Notes\nformula text"
	if got, err := extractText("xlsx", xlsx); err != nil || got != want {
		t.Errorf("xlsx:\n%q\nwant\n%q %v", got, want, err)
	}

	// A zip bomb: a small file that inflates past the limit is refused, not read into memory.
	bomb := zipOf(t, map[string]string{"word/document.xml": "<w:t>" + strings.Repeat("a", maxExtractBytes+1) + "</w:t>"})
	if _, err := extractText("docx", bomb); err == nil {
		t.Error("read past the decompression limit")
	}
}

func TestTextIsCleanedAndPaged(t *testing.T) {
	// Stripe invoices map the hyphen to NUL: show that a character is missing rather than drop it.
	if got := cleanText("BC3FEC7\x000002\r\n\x07ok  \n\n\n\nend"); got != "BC3FEC7�0002\n�ok\n\nend" {
		t.Fatalf("clean: %q", got)
	}
	text := strings.Repeat("é", 25)
	page, next := pageOf(text, 0, 10)
	if page != strings.Repeat("é", 10) || next != 10 {
		t.Fatalf("first page %q next %d", page, next)
	}
	page, next = pageOf(text, 20, 10)
	if page != strings.Repeat("é", 5) || next != 0 {
		t.Fatalf("last page %q next %d", page, next)
	}
	if page, _ := pageOf(text, 99, 10); page != "" {
		t.Fatal("past the end should be empty")
	}
}

func TestImageForClaude(t *testing.T) {
	small := pngOf(40, 30)
	data, mime, err := imageForClaude(small)
	if err != nil || mime != "image/png" || !bytes.Equal(data, small) {
		t.Fatalf("a small image should pass as it is: %s %v", mime, err)
	}

	big := pngOf(3000, 1000) // too wide: shrunk to maxImageEdge, as JPEG
	data, mime, err = imageForClaude(big)
	if err != nil || mime != "image/jpeg" {
		t.Fatalf("%s %v", mime, err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width != maxImageEdge || cfg.Height != maxImageEdge/3 {
		t.Fatalf("resized to %dx%d, %v", cfg.Width, cfg.Height, err)
	}

	// A decompression bomb: small on disk, enormous decoded. Refused from its header, before decoding.
	// A small PNG whose header claims 30000×30000 stands in for one.
	bomb := pngOf(2, 2)
	binary.BigEndian.PutUint32(bomb[16:], 30000) // IHDR width
	binary.BigEndian.PutUint32(bomb[20:], 30000) // IHDR height
	binary.BigEndian.PutUint32(bomb[29:], crc32.ChecksumIEEE(bomb[12:29]))
	if cfg, err := png.DecodeConfig(bytes.NewReader(bomb)); err != nil || cfg.Width != 30000 {
		t.Fatalf("the stand-in isn't a valid header: %v", err)
	}
	if _, _, err := imageForClaude(bomb); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("decoded a 900-megapixel image: %v", err)
	}

	// Transparent areas become white, not black, in the JPEG.
	clear := image.NewNRGBA(image.Rect(0, 0, 2000, 10))
	var cb bytes.Buffer
	png.Encode(&cb, clear)
	data, _, _ = imageForClaude(cb.Bytes())
	img, _ := jpeg.Decode(bytes.NewReader(data))
	if r, g, b, _ := img.At(5, 2).RGBA(); r < 0xf000 || g < 0xf000 || b < 0xf000 {
		t.Fatalf("transparent became %v", color.RGBA64{uint16(r), uint16(g), uint16(b), 0xffff})
	}
}

// mail_read lists attachments with an index, and the same index picks the same part's bytes.
func TestAttachmentByIndex(t *testing.T) {
	raw := crlf("From: a@example.com\nContent-Type: multipart/mixed; boundary=B\n\n--B\nContent-Type: text/plain\n\nbody\n" +
		"--B\nContent-Type: application/pdf; name=a.pdf\nContent-Disposition: attachment; filename=a.pdf\nContent-Transfer-Encoding: base64\n\nJVBERi0xLjQ=\n" +
		"--B\nContent-Type: text/calendar; name=b.ics\n\nBEGIN:VCALENDAR\n--B--\n")
	m, err := parseMessage(raw, 100, time.UTC)
	if err != nil || len(m.Attachments) != 2 || m.Attachments[0].Index != 1 || m.Attachments[1].Index != 2 {
		t.Fatalf("%+v %v", m.Attachments, err)
	}
	a, err := attachmentAt(raw, 1)
	if err != nil || a.Name != "a.pdf" || string(a.data) != "%PDF-1.4" {
		t.Fatalf("%+v %v", a, err)
	}
	a, err = attachmentAt(raw, 2)
	if err != nil || a.Name != "b.ics" || !strings.HasPrefix(string(a.data), "BEGIN:VCALENDAR") {
		t.Fatalf("%+v %v", a, err)
	}
	if _, err := attachmentAt(raw, 3); err == nil {
		t.Fatal("index past the end")
	}
}
