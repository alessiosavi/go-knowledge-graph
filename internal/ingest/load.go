package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/argerr"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/convert"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/textclean"
)

// zipMagic is the local-file magic shared by docx/xlsx/pptx/odt
// containers (the subtype is not recoverable from the magic alone).
var zipMagic = []byte("PK\x03\x04")

// Decode turns a raw body into cleaned text. Dispatch order:
//
//  1. the %PDF magic always wins (a PDF served as application/octet-stream
//     over URL must still decode as PDF);
//  2. an HTML content type or an `<html`/doctype sniff goes through
//     readability and JSON-LD rendering;
//  3. text/*, markdown and unknown-but-UTF-8 bodies are read as text
//     (markdown headings stay for the chunker);
//  4. anything else is an undecodable binary.
func Decode(body []byte, contentType string, src *url.URL) (Loaded, error) {
	body = trimBodyBOM(body)
	return decodeClassified(body, contentType, src, classifyBody(body, contentType, false))
}

type bodyRoute uint8

const (
	bodyEmpty bodyRoute = iota
	bodyPDF
	bodyHTML
	bodyText
	bodyConverter
	bodyUnsupported
)

func classifyBody(body []byte, contentType string, hasConverter bool) bodyRoute {
	switch {
	case len(body) == 0:
		return bodyEmpty
	case bytes.HasPrefix(body, []byte("%PDF")):
		if hasConverter {
			return bodyConverter
		}
		return bodyPDF
	case hasConverter && strongImageExtension(body) != "":
		return bodyConverter
	}

	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch {
	case ct == "text/html" || ct == "application/xhtml+xml" || looksLikeHTML(body):
		return bodyHTML
	case strings.HasPrefix(ct, "text/") || ct == "application/markdown" || utf8.Valid(body):
		// Text wins over weak image signatures such as "BM" and "GIF89a".
		return bodyText
	case hasConverter:
		return bodyConverter
	default:
		return bodyUnsupported
	}
}

func trimBodyBOM(body []byte) []byte {
	return bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
}

func decodeClassified(body []byte, contentType string, src *url.URL, route bodyRoute) (Loaded, error) {
	switch route {
	case bodyEmpty:
		return Loaded{}, errors.New("ingest: decode: empty body")
	case bodyPDF:
		text, title, err := PDFToText(body)
		if err != nil {
			return Loaded{}, err
		}
		return loadedText(text, title, titleSourcePDF), nil
	case bodyHTML:
		text, title := htmlToTextAndTitle(body, src)
		text = strings.TrimSpace(text)
		structured := structuredData(body)
		if text == "" && structured == "" {
			return Loaded{}, errors.New("ingest: decode html: no text content")
		}
		loaded := loadedText(text, title, titleSourceHTML)
		if structured != "" {
			if loaded.Text != "" {
				loaded.Text += "\n\n"
			}
			loaded.Text += structured
			loaded.StructuredBytes = len(structured)
			loaded.Hash = sha256Hex(loaded.Text)
		}
		return loaded, nil
	case bodyText:
		return loadedText(string(body), "", ""), nil
	default:
		return Loaded{}, fmt.Errorf("ingest: decode: undecodable binary content (content-type %q)", contentType)
	}
}

// loadedText cleans every decoded input before hashing it or handing it to
// the chunker. Initial submissions and source reloads share this path.
func loadedText(text, title, origin string) Loaded {
	if title == "" {
		origin = ""
	}
	text, stats := textclean.Clean(text)
	return Loaded{
		Text: text, Title: title, TitleSource: origin, Hash: sha256Hex(text),
		TextCleanVersion: textclean.Version, TextClean: stats,
	}
}

// looksLikeHTML sniffs a leading doctype or <html tag (with a tag
// boundary, so plain text like "<htmlfoo" passes through) on the trimmed
// body.
func looksLikeHTML(body []byte) bool {
	head := body
	if len(head) > 512 {
		head = head[:512]
	}
	trimmed := strings.ToLower(strings.TrimSpace(string(head)))
	if strings.HasPrefix(trimmed, "<!doctype") {
		return true
	}
	rest, ok := strings.CutPrefix(trimmed, "<html")
	if !ok {
		return false
	}
	return rest == "" || strings.HasPrefix(rest, ">") || strings.HasPrefix(rest, "/") ||
		strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "\t") || strings.HasPrefix(rest, "\n")
}

// DefaultLoader returns the production TextLoader. Dispatch honors an
// explicit document kind: kind=file/text inputs are never fetched (a
// URL-shaped source from a file submission must not become a network
// request), and reloads of file/text documents fail with a resubmit hint.
// URL inputs fetch through the SSRF-guarded fetcher; field precedence
// mirrors resolveIdentity (URL first, then bytes, then inline text).
//
// With a converter attached, rich binary formats (PDF, zip-based Office
// documents, images, and any binary Decode would reject) convert to markdown
// first. Conversion errors are returned to the caller.
func DefaultLoader(f *Fetcher, conv convert.Converter) TextLoader {
	return func(ctx context.Context, in Input) (Loaded, error) {
		kind := inputKind(in)
		switch kind {
		case "url":
			if in.URL == "" {
				return Loaded{}, fmt.Errorf("ingest: url input without a URL")
			}
			u, uerr := url.Parse(in.URL)
			if uerr != nil || (u.Scheme != "http" && u.Scheme != "https") {
				return Loaded{}, argerr.Errorf("ingest: cannot reload url input %q after restart; resubmit the content", in.Source)
			}
			if f == nil {
				return Loaded{}, errors.New("ingest: url input without a fetcher")
			}
			res, err := f.Fetch(ctx, in.URL)
			if err != nil {
				return Loaded{}, err
			}
			src, err := url.Parse(res.FinalURL)
			if err != nil {
				src = nil
			}
			l, err := decodeBody(ctx, conv, in, res.Body, res.ContentType, src, res.FinalURL)
			if err != nil {
				return Loaded{}, err
			}
			if l.Title == "" && in.Title != "" {
				l.Title, l.TitleSource = in.Title, titleSourceCaller
			}
			return l, nil
		case "file":
			if len(in.Bytes) == 0 {
				return Loaded{}, fmt.Errorf("ingest: cannot reload file input %q after restart; resubmit the content", in.Source)
			}
			l, err := decodeBody(ctx, conv, in, in.Bytes, "", nil, in.Source)
			if err != nil {
				return Loaded{}, err
			}
			if l.Title == "" && in.Title != "" {
				l.Title, l.TitleSource = in.Title, titleSourceCaller
			}
			return l, nil
		case "text":
			if in.Text == "" {
				return Loaded{}, fmt.Errorf("ingest: cannot reload text input %q after restart; resubmit the content", in.Source)
			}
			return loadedText(in.Text, in.Title, titleSourceCaller), nil
		default:
			return Loaded{}, fmt.Errorf("ingest: unknown input kind %q", kind)
		}
	}
}

// PrepareText runs the graph-independent preparation of an inline text submission.
func PrepareText(ctx context.Context, cfg config.IngestConfig, in Input) (graph.DocumentInput, []graph.Chunk, error) {
	in.Kind = "text"
	if in.Text == "" {
		return graph.DocumentInput{}, nil, argerr.New("empty text")
	}
	loaded, err := DefaultLoader(nil, nil)(ctx, in)
	if err != nil {
		return graph.DocumentInput{}, nil, err
	}
	doc, err := prepareSubmission(in, &loaded)
	if err != nil {
		return graph.DocumentInput{}, nil, err
	}
	chunks, err := prepareChunks(cfg, loaded.Text, 0)
	if err != nil {
		return graph.DocumentInput{}, nil, err
	}
	if len(chunks) == 0 {
		return graph.DocumentInput{}, nil, argerr.New("empty text")
	}
	return doc, chunks, nil
}

func prepareSubmission(in Input, loaded *Loaded) (graph.DocumentInput, error) {
	hash := sha256Hex(loaded.Text)
	kind, source, synthesized, err := resolveIdentity(in, hash)
	if err != nil {
		return graph.DocumentInput{}, err
	}
	title, titleSource := normalizeTitle(in.Title), titleSourceCaller
	if title == "" {
		title, titleSource = normalizeTitle(loaded.Title), loaded.TitleSource
	}
	if title == "" {
		derivationSource := source
		if synthesized {
			derivationSource = ""
		}
		title, titleSource = DeriveTitle(loaded.Text[:structuredStart(loaded.Text, loaded.StructuredBytes)], derivationSource)
	}
	finalURL := ""
	if kind == "url" {
		finalURL = in.URL
	}
	loaded.Hash = hash
	loaded.Title, loaded.TitleSource = title, titleSource
	return graph.DocumentInput{
		Kind: kind, Source: source, FinalURL: finalURL, Title: title, TitleSource: titleSource, Hash: hash, Labels: in.Labels,
		Domain: in.Domain, DomainChosen: in.Domain != "",
		DocumentDate: in.DocumentDate, DecoderInputSHA256: loaded.decoderInputSHA256, RedirectURL: loaded.redirectURL,
		TextCleanVersion: loaded.TextCleanVersion, TextClean: loaded.TextClean, ProductRefs: in.Products,
	}, nil
}

// decodeBody dispatches once. The admission check hashes the binary format,
// cleaner version, and exact decoder bytes, including any BOM the converter sees.
func decodeBody(ctx context.Context, conv convert.Converter, in Input, body []byte, contentType string, src *url.URL, source string) (Loaded, error) {
	decoderBody := trimBodyBOM(body)
	route := classifyBody(decoderBody, contentType, conv != nil)
	var filename, partType, formatKey string
	kind := inputKind(in)
	switch route {
	case bodyPDF:
		formatKey = decoderFormatKey("native-pdf", "application/pdf", ".pdf")
	case bodyConverter:
		filename, partType, formatKey = converterHints(kind, source, contentType, body)
		decoderBody = body
	}
	decoderKey, redirectURL := "", ""
	if formatKey != "" {
		decoderKey = decoderInputSHA256(formatKey, textclean.Version, decoderBody)
		if in.URL != "" && kind == "url" && source != in.URL {
			redirectURL = source
		}
		if in.beforeBinaryDecode != nil {
			if skip, err := in.beforeBinaryDecode(decoderKey, redirectURL); skip || err != nil {
				return Loaded{}, err
			}
		}
	}

	var loaded Loaded
	if route == bodyConverter {
		md, err := conv.Convert(ctx, decoderBody, filename, partType)
		if err != nil {
			return Loaded{}, fmt.Errorf("ingest: convert: %w", err)
		}
		loaded = loadedText(md, "", "")
	} else {
		var err error
		loaded, err = decodeClassified(decoderBody, contentType, src, route)
		if err != nil {
			return Loaded{}, err
		}
	}
	loaded.decoderInputSHA256, loaded.redirectURL = decoderKey, redirectURL
	return loaded, nil
}

func decoderInputSHA256(formatKey string, cleanerVersion int, body []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00", formatKey, cleanerVersion)
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

func decoderFormatKey(route, contentType, extension string) string {
	contentType = strings.TrimSpace(contentType)
	if mediaType, params, err := mime.ParseMediaType(contentType); err == nil {
		contentType = mime.FormatMediaType(mediaType, params)
	}
	// Quote each hint so arbitrary filenames cannot introduce a field separator.
	return fmt.Sprintf("%s %q %q", route, contentType, strings.ToLower(extension))
}

// converterHints derives the multipart hints and the format used for deduplication.
// It uses the filename extension so copies under different names share a format.
func converterHints(kind, source, contentType string, body []byte) (filename, partType, formatKey string) {
	filename = converterFilename(kind, source, contentType, body)
	partType = converterContentType(kind, contentType, body)
	if bytes.HasPrefix(trimBodyBOM(body), []byte("%PDF")) {
		filename = strings.TrimSuffix(filename, path.Ext(filename)) + ".pdf"
		partType = "application/pdf"
	}
	return filename, partType, decoderFormatKey("converter", partType, path.Ext(filename))
}

// converterFilename derives the multipart filename so docling picks the
// right parser: file inputs keep their submitted name; URL inputs use the
// path basename when it carries an extension, else the basename with the
// sniffed canonical extension ("document.<ext>" for opaque paths).
func converterFilename(kind, source, contentType string, body []byte) string {
	switch kind {
	case "file":
		if source != "" {
			return path.Base(source)
		}
	case "url":
		base := ""
		if u, err := url.Parse(source); err == nil {
			base = path.Base(u.Path)
		}
		if base == "." || base == "/" {
			base = ""
		}
		if base != "" && path.Ext(base) != "" {
			return base
		}
		if base == "" {
			base = "document"
		}
		if ext := converterExtension(contentType, body); ext != "" {
			return base + ext
		}
		return base
	}
	if ext := converterExtension(contentType, body); ext != "" {
		return "document" + ext
	}
	return "document.bin"
}

// converterContentType returns the multipart part's content type: URL
// fetches carry the served type; file inputs (and empty fetches) detect
// from the bytes, so the part type is never empty.
func converterContentType(kind, fetched string, body []byte) string {
	if kind == "url" && strings.TrimSpace(fetched) != "" {
		return fetched
	}
	return http.DetectContentType(body)
}

// converterExtension maps a trusted content type (or the body magic) to a
// canonical extension.
func converterExtension(contentType string, body []byte) string {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch ct {
	case "application/pdf":
		return ".pdf"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return ".docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return ".xlsx"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return ".pptx"
	case "application/vnd.oasis.opendocument.text":
		return ".odt"
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/tiff":
		return ".tiff"
	case "image/webp":
		return ".webp"
	case "image/bmp":
		return ".bmp"
	case "image/gif":
		return ".gif"
	}
	// The magic checks tolerate a leading UTF-8 BOM, like Decode and
	// classifyBody; the trimmed slice also restores the image/zip hints.
	body = trimBodyBOM(body)
	if bytes.HasPrefix(body, []byte("%PDF")) {
		return ".pdf"
	}
	if ext := strongImageExtension(body); ext != "" {
		return ext
	}
	return weakImageExtension(body)
}

// strongImageExtension sniffs magics that cannot be confused with text.
// Zip bodies map to the canonical OOXML extension (.docx — the container
// subtype is not recoverable from the magic alone, and a served content
// type wins upstream).
func strongImageExtension(body []byte) string {
	switch {
	case bytes.HasPrefix(body, []byte{0x89, 'P', 'N', 'G'}):
		return ".png"
	case bytes.HasPrefix(body, []byte{0xFF, 0xD8, 0xFF}):
		return ".jpg"
	case bytes.HasPrefix(body, []byte{'I', 'I', 0x2A, 0x00}) || bytes.HasPrefix(body, []byte{'M', 'M', 0x00, 0x2A}):
		return ".tiff"
	case len(body) >= 12 && bytes.HasPrefix(body, []byte("RIFF")) && bytes.Equal(body[8:12], []byte("WEBP")):
		return ".webp"
	case bytes.HasPrefix(body, zipMagic):
		return ".docx"
	}
	return ""
}

// weakImageExtension sniffs magics that short ASCII prose can also start
// with ("BM", "GIF8?a"); callers must have classified the body as binary
// first.
func weakImageExtension(body []byte) string {
	switch {
	case bytes.HasPrefix(body, []byte{'B', 'M'}):
		return ".bmp"
	case bytes.HasPrefix(body, []byte("GIF87a")) || bytes.HasPrefix(body, []byte("GIF89a")):
		return ".gif"
	}
	return ""
}
