package convert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

// doclingErrorBodyCap mirrors the other HTTP clients' hygiene.
const doclingErrorBodyCap = 4 << 10 // 4KB

const doclingWaitGuidance = "the converter did not answer within its wait and may still be processing the file. Retry once it is idle or split the file"

func doclingDeadlineError() error {
	return fmt.Errorf("convert: docling: %w: %s (%w)", ErrConverterTimeout, doclingWaitGuidance, context.DeadlineExceeded)
}

// doclingConversionError accepts current ErrorItem objects and legacy strings.
type doclingConversionError struct {
	Message  string `json:"error_message"`
	Category string `json:"category"`
	PageNo   *int   `json:"page_no"`
}

func (e *doclingConversionError) UnmarshalJSON(data []byte) error {
	var message string
	if err := json.Unmarshal(data, &message); err == nil {
		*e = doclingConversionError{Message: message}
		return nil
	}
	type errorItem doclingConversionError
	var item struct {
		errorItem
		LegacyMessage string `json:"message"`
	}
	if err := json.Unmarshal(data, &item); err != nil {
		return err
	}
	*e = doclingConversionError(item.errorItem)
	if e.Message == "" {
		e.Message = item.LegacyMessage
	}
	return nil
}

// Docling is the docling-serve client (stable v1 sync endpoint). Safe for
// concurrent use.
type Docling struct {
	client           *http.Client
	url              string
	apiKey           string
	maxBytes         int64
	documentTimeoutS int
	ocrEngine        string
	ocrLangs         []string
}

// newDocling builds the client from Converter config.
func newDocling(c config.ConverterConfig) *Docling {
	maxMB := c.MaxResponseMB
	if maxMB <= 0 {
		maxMB = 32
	}
	ocrEngine := c.OCREngine
	if ocrEngine == "" {
		ocrEngine = "tesseract"
	}
	var ocrLangs []string
	for _, lang := range strings.Split(c.OCRLang, ",") {
		if lang = strings.TrimSpace(lang); lang != "" {
			ocrLangs = append(ocrLangs, lang)
		}
	}
	return &Docling{
		client:           &http.Client{Timeout: time.Duration(c.EffectiveTimeoutS()) * time.Second},
		url:              strings.TrimRight(c.URL, "/") + "/v1/convert/file",
		apiKey:           c.APIKey,
		ocrEngine:        ocrEngine,
		ocrLangs:         ocrLangs,
		maxBytes:         int64(maxMB) << 20,
		documentTimeoutS: c.EffectiveDocumentTimeoutS(),
	}
}

// Convert posts the document to POST /v1/convert/file as multipart and
// returns the markdown. The filename and content type are always sent:
// docling picks its parser from them. A document timeout, a failure status,
// or an empty result returns an error. Other partial successes with markdown
// are accepted with a warning. Non-2xx responses surface the capped body.
func (d *Docling) Convert(ctx context.Context, body []byte, filename, contentType string) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files"; filename=%q`, filename))
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	part, err := mw.CreatePart(h)
	if err != nil {
		return "", fmt.Errorf("convert: docling: encode request: %w", err)
	}
	if _, err := part.Write(body); err != nil {
		return "", fmt.Errorf("convert: docling: encode request: %w", err)
	}
	// docling-serve v1.38+ uses OCR preset IDs (including tesseract and easyocr); keep
	// accepting the existing converter.ocr_engine configuration name.
	fields := [][2]string{
		{"to_formats", "md"},
		{"ocr_preset", d.ocrEngine},
		{"image_export_mode", "placeholder"},
		{"document_timeout", strconv.Itoa(d.documentTimeoutS)},
	}
	// The tesseract preset's default language list includes models the
	// image does not ship (spa), which fails every OCR conversion; send the
	// configured languages explicitly, one field per language.
	for _, lang := range d.ocrLangs {
		fields = append(fields, [2]string{"ocr_lang", lang})
	}
	for _, field := range fields {
		if err := mw.WriteField(field[0], field[1]); err != nil {
			return "", fmt.Errorf("convert: docling: encode request: %w", err)
		}
	}
	if err := mw.Close(); err != nil {
		return "", fmt.Errorf("convert: docling: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, &buf)
	if err != nil {
		return "", fmt.Errorf("convert: docling: build request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if d.apiKey != "" {
		req.Header.Set("X-Api-Key", d.apiKey)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		// Never echo the endpoint: classify the transport failure instead.
		switch {
		case errors.Is(err, context.Canceled):
			return "", fmt.Errorf("convert: docling: request canceled: %w", context.Canceled)
		case errors.Is(err, context.DeadlineExceeded):
			return "", doclingDeadlineError()
		default:
			return "", errors.New("convert: docling: request failed (endpoint unreachable or invalid)")
		}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, err := io.ReadAll(io.LimitReader(resp.Body, doclingErrorBodyCap))
		detail := strings.TrimSpace(string(msg))
		if resp.StatusCode == http.StatusGatewayTimeout {
			return "", fmt.Errorf("convert: docling: %w: %s (HTTP %d): %s", ErrConverterTimeout, doclingWaitGuidance, resp.StatusCode, detail)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "", doclingDeadlineError()
		}
		return "", fmt.Errorf("convert: docling: HTTP %d: %s", resp.StatusCode, detail)
	}
	var parsed struct {
		Document struct {
			MDContent string `json:"md_content"`
		} `json:"document"`
		Status string                   `json:"status"`
		Errors []doclingConversionError `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, d.maxBytes)).Decode(&parsed); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", doclingDeadlineError()
		}
		return "", fmt.Errorf("convert: docling: decode response: %w", err)
	}
	if parsed.Status == "partial_success" || parsed.Status == "failure" {
		timedOut := false
		pages := make(map[int]struct{})
		for _, item := range parsed.Errors {
			if item.Category == "timeout" {
				timedOut = true
				if item.PageNo != nil {
					pages[*item.PageNo] = struct{}{}
				}
			}
		}
		if timedOut {
			return "", fmt.Errorf("convert: docling: %w: conversion exceeded the %d s document budget (pages reporting a timeout: %d); split the file into smaller parts",
				ErrConversionTimeout, d.documentTimeoutS, len(pages))
		}
	}
	md := parsed.Document.MDContent
	if parsed.Status == "failure" || strings.TrimSpace(md) == "" {
		reason := parsed.Status
		if len(parsed.Errors) > 0 {
			reason = parsed.Errors[0].Message
		}
		if reason == "" {
			reason = "empty markdown"
		}
		return "", fmt.Errorf("convert: docling: conversion failed: %s", reason)
	}
	if parsed.Status != "success" {
		// partial_success (and skipped) with content is accepted, loudly:
		// the document carries whatever was converted.
		slog.Warn("convert: docling returned a non-success conversion status", "status", parsed.Status, "errors", parsed.Errors)
	}
	return md, nil
}
