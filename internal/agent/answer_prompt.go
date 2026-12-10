package agent

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

const answerProductExample = "shop.example:123"
const answerSelectionTrigger = "When the shopper asks for a kind of product or describes what they need without naming or pointing to specific products"

const answerMarkerRule = "Use [[product_id]] for a product that answers the request. " +
	answerSelectionTrigger + ", answer with a selection: unless the shopper asks for a number of products, mark every product you read that fits the request, not one example, and if only one fits, say so. " +
	"Refer to recommendation candidates you rule out and products the shopper excludes by name only, without a marker. " +
	"When making recommendations, if no candidate meets the request, say so and use no product marker for recommendation candidates or for products you suggest instead, other than products the shopper asked about. " +
	"Keep [[product_id]] markers for products the shopper explicitly asked to compare or asked about, " +
	"even if they do not meet the request, unless the shopper excludes them. " +
	"Place each product marker right after its name, using the full store-prefixed product_id " +
	"(for example Example Lamp [[" + answerProductExample + "]]); " +
	"if a product_id contains brackets, commas, spaces or a line break, use its id instead. " +
	"Mark each passage you rely on as [[chunk id]], one marker per id. Write no other ids, hashes or links."

const answerMarkerExample = "Example with placeholder ids (not real products): \"Example Lamp [[" + answerProductExample + "]] is dimmable.\""

const answerRetrievalRules = "- When the shopper names or points to specific products, find and open each of them " +
	"(search by name or code, or get_product by a known id) before answering.\n" +
	"- For how-to-use or specification questions about a product, call get_product with with_texts true, " +
	"read the documents its pages list with get_chunks, and when a page is partial or lists fewer chunks than it has, " +
	"continue with chunk neighbours or a chunk search for the product; answer every point asked from what you read. " +
	"If a point is not in what you read, say it is not documented. Do not estimate or round numbers you did not read.\n" +
	"- " + answerSelectionTrigger + ", open up to 5 of the best-matching product hits with get_product in the same turn before answering, and mark only products you opened.\n"

const answerQuestionHeading = "New question:"
const answerQuestionBoundary = `everything after the first line that is exactly "` + answerQuestionHeading + `"`
const answerNamedProductsPreambles = "conversation context or a catalogue lookup block"
const answerSearchQuerySource = `the shopper's current question (` + answerQuestionBoundary + ` when conversation context is present, otherwise the whole message)`
const answerNamedProductsSearchQuerySource = `the shopper's current question (` + answerQuestionBoundary + ` when ` + answerNamedProductsPreambles + ` is present, otherwise the whole message)`

const answerEvidenceBeforeBoundary = `- Do not say a product lacks a feature unless what you read says so.
- When the user message contains `
const answerEvidenceAfterBoundary = ` is the shopper's current request. Use products on screen and conversation history only to resolve references such as "this", "these", or "the second one".
- Answer in the language of the shopper's current question.
`
const answerEvidenceRules = answerEvidenceBeforeBoundary + "conversation context, " + answerQuestionBoundary + answerEvidenceAfterBoundary
const answerNamedProductsEvidenceRules = answerEvidenceBeforeBoundary + answerNamedProductsPreambles + ", " + answerQuestionBoundary + answerEvidenceAfterBoundary

const answerFinalPromptPrefix = finalPromptOpening + answerMarkerRule + "\n" + "- " + answerMarkerExample + "\n"
const answerFinalPromptSuffix = "- If a point asked was not in the evidence you read, say it could not be verified."
const answerFinalPrompt = answerFinalPromptPrefix + answerEvidenceRules + answerFinalPromptSuffix
const answerNamedProductsFinalPrompt = answerFinalPromptPrefix + answerNamedProductsEvidenceRules + answerFinalPromptSuffix

func configuredAnswerPrompts(ctx context.Context, cfg config.Config) (string, string) {
	rules, querySource, final, systemRule := answerEvidenceRules, answerSearchQuerySource, answerFinalPrompt, ""
	if cfg.Agent.AnswerNamedProducts {
		rules, querySource, final = answerNamedProductsEvidenceRules, answerNamedProductsSearchQuerySource, answerNamedProductsFinalPrompt
		systemRule = answerNamedProductsSystemRule
	}
	return withProductSearchRule(answerSystemPrompt(ctx, rules)+systemRule, cfg.ProductText.Search, querySource), final
}

// EvalAnswerPrompts returns the configured prompts before request-specific scope is inserted.
func EvalAnswerPrompts(cfg config.Config) (system, final string) {
	return configuredAnswerPrompts(context.Background(), cfg)
}

func answerSystemPrompt(ctx context.Context, evidenceRules string) string {
	return promptOpening + "- " + answerMarkerRule + "\n" + "- " + answerMarkerExample + "\n" +
		promptBeforeProductExample + answerProductExample + promptAfterProductExample +
		answerRetrievalRules + evidenceRules +
		"- When the question names a period, pass since/until to search and list_documents." +
		domainPromptSuffix(ctx)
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
