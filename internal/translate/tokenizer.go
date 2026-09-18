package translate

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"codex-proxy-for-claude/internal/canonical"
	"github.com/tiktoken-go/tokenizer"
)

var (
	o200kOnce  sync.Once
	o200kCodec tokenizer.Codec
	o200kErr   error
)

func CountLocalTokens(request canonical.Request) (int64, error) {
	return CountLocalTokensWithContext(request, canonical.PipelineContext{Subscription: "pro", DropContinuity: true}, nil, nil)
}

func CountLocalTokensWithContext(request canonical.Request, context canonical.PipelineContext, store *SigStore, hmacKey []byte) (int64, error) {
	count, _, err := CountLocalTokensWithDiagnostics(request, context, store, hmacKey)
	return count, err
}

// CountLocalTokensWithDiagnostics returns the same bounded local estimate as
// CountLocalTokensWithContext plus whether signed thinking continuity could not
// be restored for the selected subscription.
func CountLocalTokensWithDiagnostics(request canonical.Request, context canonical.PipelineContext, store *SigStore, hmacKey []byte) (int64, bool, error) {
	names, err := buildToolNames(request.Tools)
	if err != nil {
		return 0, false, errors.New("invalid request")
	}
	input, continuityMiss, err := responseInput(request, names.withHistorical(request.Messages), context, store, hmacKey)
	if err != nil {
		return 0, false, err
	}
	tools := make([]responseTool, 0, len(request.Tools))
	for _, tool := range request.Tools {
		tools = append(tools, responseTool{Type: "function", Name: names.forward[tool.Name], Description: tool.Description, Parameters: append(json.RawMessage(nil), tool.InputSchema...)})
	}
	var instructions *string
	if len(request.System) != 0 {
		joined := strings.Join(request.System, "\n")
		instructions = &joined
	}
	prefix, err := json.Marshal(struct {
		Instructions *string        `json:"instructions,omitempty"`
		Input        []any          `json:"input"`
		Tools        []responseTool `json:"tools,omitempty"`
	}{Instructions: instructions, Input: input, Tools: tools})
	if err != nil {
		return 0, false, errors.New("encode token prefix")
	}
	o200kOnce.Do(func() { o200kCodec, o200kErr = tokenizer.Get(tokenizer.O200kBase) })
	if o200kErr != nil {
		return 0, false, errors.New("initialize o200k tokenizer")
	}
	count, err := o200kCodec.Count(string(prefix))
	if err != nil {
		return 0, false, errors.New("count local tokens")
	}
	if count < 1 && len(prefix) != 0 {
		count = 1
	}
	return int64(count), continuityMiss, nil
}
