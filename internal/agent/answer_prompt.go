package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const answerProductExample = "shop.example:123"
const answerSelectionTrigger = "When the shopper asks for a kind of product or describes what they need without naming or pointing to specific products"

const answerProductMarker = "Use [[product_id]] for a product that answers the request."
const answerMarkerCap = "Use at most %d product markers. This cap takes precedence over the other product marker rules."
const answerNamedSelection = "If the shopper names more products than the cap allows, mark the first eligible products in the order the shopper named them, up to the cap, and compare the rest in prose without product markers. " +
	"Refer to recommendation candidates you rule out and products the shopper excludes by name only, without a marker. " +
	"When making recommendations, if no candidate meets the request, say so and use no product marker for recommendation candidates or for products you suggest instead, other than products the shopper asked about. " +
	"Keep [[product_id]] markers for products the shopper explicitly asked to compare or asked about, " +
	"even if they do not meet the request, unless the shopper excludes them."
const answerMarkerFormat = "Place each product marker right after its name, using the full store-prefixed product_id " +
	"(for example Example Lamp [[" + answerProductExample + "]]); " +
	"if a product_id contains brackets, commas, spaces or a line break, use its id instead. " +
	"Mark each passage you rely on as [[chunk id]], one marker per id. Write no other ids, hashes or links."

const answerMarkerRule = answerProductMarker + " " +
	answerSelectionTrigger + ", answer with a selection: unless the shopper asks for a number of products, mark every product you opened that fits the request, not one example, and if only one fits, say so. " +
	answerMarkerCap + " " + answerNamedSelection + " " + answerMarkerFormat

const answerMarkerExample = "Example with placeholder ids (not real products): \"Example Lamp [[" + answerProductExample + "]] is dimmable.\""
const answerMarkerInstructions = answerMarkerRule + "\n- " + answerMarkerExample + "\n"

const answerReadNamedProducts = "- When the shopper names or points to specific products, find and open each of them " +
	"(search by name or code, or get_product by a known id) before answering.\n"
const answerReadProductSpecs = "- For how-to-use or specification questions about a product, call get_product with with_texts true, " +
	"read the documents its pages list with get_chunks, and when a page is partial or lists fewer chunks than it has, " +
	"continue with chunk neighbours or a chunk search for the product"
const answerNotDocumented = "If a point is not in what you read, say it is not documented."
const answerNoEstimates = "Do not estimate or round numbers you did not read."
const answerEvidenceDetail = answerNotDocumented + " " + answerNoEstimates
const answerTurnCallLimit = "Request at most %d get_product calls per turn, with searches and other tool calls counting toward the same limit."
const answerMarkOpenedProducts = "Mark only products you opened."
const answerRetrievalRules = answerReadNamedProducts + answerReadProductSpecs + "; answer every point asked from what you read. " + answerEvidenceDetail + "\n" +
	"- " + answerSelectionTrigger + ", open every product hit that may fit, up to %d. " +
	answerTurnCallLimit + " Continue on the next turn until you have opened them or the tool budget runs out. " + answerMarkOpenedProducts + "\n"

const answerQuestionHeading = "New question:"
const answerQuestionBoundary = `everything after the first line that is exactly "` + answerQuestionHeading + `"`
const answerNamedProductsPreambles = "conversation context or a catalogue lookup block"
const answerSearchQuerySource = `the shopper's current question (` + answerQuestionBoundary + ` when conversation context is present, otherwise the whole message)`
const answerNamedProductsSearchQuerySource = `the shopper's current question (` + answerQuestionBoundary + ` when ` + answerNamedProductsPreambles + ` is present, otherwise the whole message)`

const answerProductEvidenceRule = "- Do not say a product lacks a feature unless what you read says so.\n"
const answerLanguageRule = "- Answer in the language of the shopper's current question.\n"
const answerEvidenceBeforeBoundary = answerProductEvidenceRule + "- When the user message contains "
const answerEvidenceAfterBoundary = ` is the shopper's current request. Use products on screen and conversation history only to resolve references such as "this", "these", or "the second one".
` + answerLanguageRule
const answerEvidenceRules = answerEvidenceBeforeBoundary + "conversation context, " + answerQuestionBoundary + answerEvidenceAfterBoundary
const answerNamedProductsEvidenceRules = answerEvidenceBeforeBoundary + answerNamedProductsPreambles + ", " + answerQuestionBoundary + answerEvidenceAfterBoundary

const answerFinalPromptSuffix = "- If a point asked was not in the evidence you read, say it could not be verified."
const answerDateFilterRule = "- When the question names a period, pass since/until to search and list_documents."

func (s *Server) structuredAnswerPrompts(ctx context.Context, question string, answer *answerLoopState, callLimit int) ([]chatMessage, string, error) {
	var catalogue string
	if s.cfg.Agent.AnswerNamedProducts {
		var candidates []graph.Product
		catalogue, candidates = s.answerNamedProducts(ctx, question)
		if answer.responses == nil {
			answer.Seen.recordProducts(candidates)
		}
	}
	if response := answer.responses; response != nil {
		ref, err := s.responseReference(ctx, answer, catalogue)
		if err != nil {
			if errors.Is(err, errCompactionFailed) {
				return nil, "", err
			}
			return nil, "", fmt.Errorf("%w: %w", errAnswerGraphRead, err)
		}
		prompt, err := responseAnswerPrompts(ctx, s.cfg, responsePromptInput{
			input: question, instructions: response.instructions, mode: response.instructionsMode,
			maxProducts: answer.maxProducts, callLimit: callLimit,
			reference: ref,
		})
		return prompt.messages, prompt.finalSystem, err
	}
	system, final := configuredAnswerPrompts(ctx, s.cfg, answer.maxProducts, callLimit)
	return []chatMessage{
		{Role: "system", Content: system},
		{Role: "user", Content: answerUserContent(question, answer.conversation, catalogue)},
	}, final, nil
}

func configuredAnswerPrompts(ctx context.Context, cfg config.Config, maxProducts, callLimit int) (string, string) {
	rules, querySource, systemRule := answerEvidenceRules, answerSearchQuerySource, ""
	if cfg.Agent.AnswerNamedProducts {
		rules, querySource = answerNamedProductsEvidenceRules, answerNamedProductsSearchQuerySource
		systemRule = answerNamedProductsSystemRule
	}
	system := withProductSearchRule(answerSystemPrompt(ctx, rules, maxProducts, callLimit)+systemRule, cfg.ProductText.Search, querySource)
	return system, answerFinalPrompt(rules, maxProducts)
}

// EvalAnswerPrompts returns the prompts for the configured limits before request-specific scope is inserted.
func EvalAnswerPrompts(cfg config.Config) (system, final string) {
	return configuredAnswerPrompts(context.Background(), cfg, cfg.Agent.AnswerProductLimit(), cfg.Agent.ToolCallLimit())
}

func answerFinalPrompt(evidenceRules string, maxProducts int) string {
	return finalPromptOpening + fmt.Sprintf(answerMarkerInstructions, maxProducts) +
		evidenceRules + answerFinalPromptSuffix
}

func answerSystemPrompt(ctx context.Context, evidenceRules string, maxProducts, callLimit int) string {
	return promptOpening + "- " + fmt.Sprintf(answerMarkerInstructions, maxProducts) +
		promptBeforeProductExample + answerProductExample + promptAfterProductExample +
		fmt.Sprintf(answerRetrievalRules, maxProducts, callLimit) + evidenceRules +
		answerDateFilterRule + domainPromptSuffix(ctx)
}

func answerUserContent(question string, conversation *AnswerContext, catalogue string) string {
	hasConversation := conversation != nil && (len(conversation.ProductIDs) > 0 || len(conversation.History) > 0)
	if !hasConversation && catalogue == "" {
		return question
	}
	var content strings.Builder
	if hasConversation {
		content.WriteString("Conversation context (same shop, for reference only).")
		if len(conversation.ProductIDs) > 0 {
			content.WriteString("\nProducts on screen:")
			for _, id := range conversation.ProductIDs {
				content.WriteByte('\n')
				content.WriteString(quoteAnswerContext(id))
			}
		}
		if len(conversation.History) > 0 {
			content.WriteString("\nConversation so far:")
			for _, turn := range conversation.History {
				content.WriteByte('\n')
				content.WriteString(turn.Role)
				content.WriteString(": ")
				content.WriteString(quoteAnswerContext(turn.Text))
			}
		}
		content.WriteString("\n\n")
	}
	if catalogue != "" {
		content.WriteString(catalogue)
		content.WriteString("\n\n")
	}
	content.WriteString(answerQuestionHeading + "\n")
	content.WriteString(question)
	return content.String()
}

func quoteAnswerContext(text string) string {
	var quoted strings.Builder
	encoder := json.NewEncoder(&quoted)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text) // Encoding a string to a strings.Builder cannot fail.
	// JSON escapes U+2028 and U+2029, but leaves U+0085 (next line) literal.
	return strings.ReplaceAll(strings.TrimSuffix(quoted.String(), "\n"), "\u0085", `\u0085`)
}
