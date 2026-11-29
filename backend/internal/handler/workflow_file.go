package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxBriefFileBytes   = 10 << 20
	maxBriefUploadBytes = maxBriefFileBytes + (1 << 20)
	maxBriefTextRunes   = 200_000
	maxDocxXMLBytes     = 32 << 20
	pdfExtractTimeout   = 10 * time.Second
)

var (
	errBriefTextTooLong        = fmt.Errorf("uploaded document exceeds %d characters", maxBriefTextRunes)
	errPDFExtractorUnavailable = errors.New("PDF text extractor is unavailable")
)

func briefFileSource(filename string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".docx":
		return "docx"
	case ".pdf":
		return "pdf"
	case ".txt", ".md", ".json":
		return "txt"
	default:
		return ""
	}
}

func extractBriefFileText(ctx context.Context, source string, data []byte) (string, error) {
	var text string
	var err error
	switch source {
	case "docx":
		text, err = extractTextFromDocx(data)
	case "pdf":
		text, err = extractTextFromPDF(ctx, data)
	case "txt":
		if utf8.Valid(data) {
			text = string(data)
		} else {
			text = extractPrintableASCII(data)
		}
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("uploaded file contains no extractable text")
	}
	if utf8.RuneCountInString(text) > maxBriefTextRunes {
		return "", errBriefTextTooLong
	}
	return text, nil
}

func extractTextFromDocx(data []byte) (string, error) {
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	for _, f := range r.File {
		if f.Name == "word/document.xml" {
			if f.UncompressedSize64 > maxDocxXMLBytes {
				return "", errors.New("DOCX document XML exceeds the extraction limit")
			}
			rc, err := f.Open()
			if err != nil {
				return "", err
			}
			defer rc.Close()
			return parseDocxXML(rc)
		}
	}
	return "", fmt.Errorf("word/document.xml not found")
}

func parseDocxXML(r io.Reader) (string, error) {
	decoder := xml.NewDecoder(r)
	var paragraphs []string
	var cur strings.Builder
	inText := false

	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch se := tok.(type) {
		case xml.StartElement:
			if se.Name.Local == "t" {
				inText = true
			}
		case xml.EndElement:
			if se.Name.Local == "t" {
				inText = false
			} else if se.Name.Local == "p" {
				pText := strings.TrimSpace(cur.String())
				if pText != "" {
					paragraphs = append(paragraphs, pText)
				}
				cur.Reset()
			}
		case xml.CharData:
			if inText {
				cur.Write(se)
			}
		}
	}
	if pText := strings.TrimSpace(cur.String()); pText != "" {
		paragraphs = append(paragraphs, pText)
	}
	return strings.Join(paragraphs, "\n"), nil
}

func extractTextFromPDF(ctx context.Context, data []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, pdfExtractTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "pdftotext", "-enc", "UTF-8", "-nopgbrk", "-", "-")
	cmd.Stdin = bytes.NewReader(data)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", errPDFExtractorUnavailable
	}
	if err := cmd.Start(); err != nil {
		return "", errPDFExtractorUnavailable
	}

	const maxTextBytes = maxBriefTextRunes * utf8.UTFMax
	output, readErr := io.ReadAll(io.LimitReader(stdout, maxTextBytes+1))
	_ = stdout.Close()
	waitErr := cmd.Wait()
	if len(output) > maxTextBytes {
		return "", errBriefTextTooLong
	}
	if ctx.Err() != nil {
		return "", errors.New("PDF text extraction exceeded its time limit")
	}
	if readErr != nil || waitErr != nil {
		return "", errors.New("could not read PDF text")
	}
	return strings.TrimSpace(string(output)), nil
}

func extractPrintableASCII(data []byte) string {
	var sb strings.Builder
	for _, b := range data {
		if (b >= 32 && b <= 126) || b == '\n' || b == '\t' {
			sb.WriteByte(b)
		}
	}
	return strings.TrimSpace(sb.String())
}
