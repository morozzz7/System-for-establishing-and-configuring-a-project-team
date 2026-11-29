package handler_test

import (
	"archive/zip"
	"bytes"
	"testing"
)

func docxBrief(t *testing.T) []byte {
	t.Helper()
	buf := &bytes.Buffer{}
	zw := zip.NewWriter(buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	xmlData := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:r><w:t>Разработать сервис на Go</w:t></w:r></w:p>
    <w:p><w:r><w:t>Срок 6 месяцев.</w:t></w:r></w:p>
  </w:body>
</w:document>`
	if _, err := w.Write([]byte(xmlData)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}
