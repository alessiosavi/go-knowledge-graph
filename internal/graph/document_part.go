package graph

import (
	"regexp"
	"strconv"
	"strings"
)

// DocumentPart identifies the page range and original file name of a split document.
type DocumentPart struct {
	Base, Ext          string
	PageStart, PageEnd int
}

var (
	documentPartExtension = regexp.MustCompile(`\.[A-Za-z0-9]{1,5}$`)
	documentPartStem      = regexp.MustCompile(`^(.+)-p(\d{3,6})-(\d{3,6})$`)
)

// ParseDocumentPart recognizes a split file by its source name.
func ParseDocumentPart(sourceKind, source string) (DocumentPart, bool) {
	if sourceKind != "file" || strings.ContainsAny(source, "?#") {
		return DocumentPart{}, false
	}
	lastSlash := strings.LastIndexByte(source, '/') + 1
	segment := source[lastSlash:]
	ext := documentPartExtension.FindString(segment)
	match := documentPartStem.FindStringSubmatch(strings.TrimSuffix(segment, ext))
	if match == nil {
		return DocumentPart{}, false
	}
	// Each page capture contains at most six ASCII digits.
	start, _ := strconv.Atoi(match[2])
	end, _ := strconv.Atoi(match[3])
	if start < 1 || start > end || end > 100000 {
		return DocumentPart{}, false
	}
	return DocumentPart{Base: source[:lastSlash] + match[1], Ext: ext, PageStart: start, PageEnd: end}, true
}
