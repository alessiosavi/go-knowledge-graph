package agent

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type answerPassagePart struct {
	SourceKey string `json:"source_key"`
	PageStart int    `json:"page_start"`
	PageEnd   int    `json:"page_end"`
}

type answerSource struct {
	Key       string                 `json:"key"`
	Kind      string                 `json:"kind"`
	Title     string                 `json:"title"`
	Documents []answerSourceDocument `json:"documents"`
}

type answerSourceDocument struct {
	DocumentID string   `json:"document_id"`
	Title      string   `json:"title"`
	Source     string   `json:"source"`
	Label      string   `json:"label"`
	PageStart  *int     `json:"page_start"`
	PageEnd    *int     `json:"page_end"`
	PassageIDs []string `json:"passage_ids"`
}

// buildAnswerSources annotates part passages and groups their cited documents.
func buildAnswerSources(passages []answerPassage, docs map[string]graph.ChunkDocument) []answerSource {
	type partGroup struct {
		index     int
		base      string
		documents map[string]int
	}
	sources := make([]answerSource, 0, len(passages))
	groups := make(map[string]partGroup)
	for i := range passages {
		passage := &passages[i]
		doc := docs[passage.ChunkID]
		member := answerSourceDocument{DocumentID: doc.DocumentID, Title: doc.Title, Source: doc.Source}
		part, ok := graph.ParseDocumentPart(doc.SourceKind, doc.Source)
		if !ok {
			member.PassageIDs = []string{passage.ChunkID}
			sources = append(sources, answerSource{
				Key: "chunk:" + passage.ChunkID, Kind: "passage",
				Title: cmp.Or(doc.Title, doc.Source, doc.DocumentID), Documents: []answerSourceDocument{member},
			})
			continue
		}

		key := "part:" + strconv.Quote(doc.Domain) + ":" + strconv.Quote(part.Base) + ":" + strconv.Quote(part.Ext)
		passage.Part = &answerPassagePart{SourceKey: key, PageStart: part.PageStart, PageEnd: part.PageEnd}
		group, found := groups[key]
		if !found {
			group = partGroup{index: len(sources), base: part.Base, documents: make(map[string]int)}
			groups[key] = group
			sources = append(sources, answerSource{Key: key, Kind: "part"})
		}
		source := &sources[group.index]
		index, found := group.documents[doc.DocumentID]
		if !found {
			index = len(source.Documents)
			group.documents[doc.DocumentID] = index
			member.PageStart, member.PageEnd = new(part.PageStart), new(part.PageEnd)
			if part.PageStart == part.PageEnd {
				member.Label = fmt.Sprintf("p. %d", part.PageStart)
			} else {
				member.Label = fmt.Sprintf("pp. %d–%d", part.PageStart, part.PageEnd)
			}
			source.Documents = append(source.Documents, member)
		}
		source.Documents[index].PassageIDs = append(source.Documents[index].PassageIDs, passage.ChunkID)
	}

	for _, group := range groups {
		source := &sources[group.index]
		slices.SortFunc(source.Documents, func(a, b answerSourceDocument) int {
			return cmp.Or(cmp.Compare(*a.PageStart, *b.PageStart), cmp.Compare(*a.PageEnd, *b.PageEnd),
				cmp.Compare(a.DocumentID, b.DocumentID))
		})
		source.Title = answerPartHeading(group.base, source.Documents)
	}
	return sources
}

var answerPartTitleSuffix = regexp.MustCompile(`(?i)\s+p0*([1-9]\d*)\s+0*([1-9]\d*)\s*$`)

func answerPartHeading(base string, documents []answerSourceDocument) string {
	var common string
	for _, doc := range documents {
		match := answerPartTitleSuffix.FindStringSubmatch(doc.Title)
		if match == nil || match[1] != strconv.Itoa(*doc.PageStart) || match[2] != strconv.Itoa(*doc.PageEnd) {
			common = ""
			break
		}
		title := strings.TrimSpace(strings.TrimSuffix(doc.Title, match[0]))
		if title == "" || (common != "" && common != title) {
			common = ""
			break
		}
		common = title
	}
	if common != "" {
		return common
	}
	segment := base[strings.LastIndexByte(base, '/')+1:]
	words := strings.FieldsFunc(segment, func(r rune) bool { return r == '-' || r == '_' || r == ' ' })
	return cmp.Or(strings.TrimSpace(strings.Join(words, " ")), segment)
}
