package translate

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"codex-proxy-for-claude/internal/canonical"
	"github.com/dlclark/regexp2"
	"github.com/tiktoken-go/tokenizer"
)

var (
	o200kOnce  sync.Once
	o200kCodec tokenizer.Codec
	o200kErr   error
	o200kSplit *regexp2.Regexp
)

// o200kSplitPattern is the o200k_base pre-tokenizer pattern of
// github.com/tiktoken-go/tokenizer/codec (NewO200kBase), used only to find
// pieces longer than tokenPieceChunkBytes.
const o200kSplitPattern = `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+|\s+(?!\S)|\s+`

// tokenPieceChunkBytes bounds the length of one pre-tokenized piece handed to
// the o200k byte-pair merge, which is quadratic in piece length: a single
// 40 KB run of one character took 640 ms and 900 KB over five minutes. A
// longer piece is encoded as independent chunks of at most this many bytes,
// cut at UTF-8 boundaries; text without such a piece counts exactly as the
// codec counts it.
const tokenPieceChunkBytes = 1024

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
	count, err := countO200k(string(prefix))
	if err != nil {
		return 0, false, err
	}
	if count < 1 && len(prefix) != 0 {
		count = 1
	}
	return int64(count), continuityMiss, nil
}

// countO200k counts text with the o200k codec, encoding any pre-tokenized
// piece longer than tokenPieceChunkBytes as bounded independent chunks.
func countO200k(text string) (int, error) {
	o200kOnce.Do(func() {
		o200kCodec, o200kErr = tokenizer.Get(tokenizer.O200kBase)
		if o200kErr == nil {
			o200kSplit, o200kErr = regexp2.Compile(o200kSplitPattern, regexp2.None)
		}
	})
	if o200kErr != nil {
		return 0, errors.New("initialize o200k tokenizer")
	}
	count := func(s string) (int, error) {
		n, err := o200kCodec.Count(s)
		if err != nil {
			return 0, errors.New("count local tokens")
		}
		return n, nil
	}
	if !mayHaveLongPiece(text) {
		return count(text)
	}
	runes := []rune(text)
	match, err := o200kSplit.FindRunesMatch(runes)
	if err != nil {
		return 0, errors.New("count local tokens")
	}
	total, segment := 0, 0 // runes[segment:] is not yet counted
	for match != nil {
		start, end := match.Index, match.Index+match.Length
		if piece := string(runes[start:end]); len(piece) > tokenPieceChunkBytes {
			n, err := count(string(runes[segment:start]))
			if err != nil {
				return 0, err
			}
			total += n
			for len(piece) > 0 {
				cut := min(len(piece), tokenPieceChunkBytes)
				for cut < len(piece) && cut > 0 && !utf8.RuneStart(piece[cut]) {
					cut--
				}
				if n, err = count(piece[:cut]); err != nil {
					return 0, err
				}
				total += n
				piece = piece[cut:]
			}
			segment = end
		}
		if match, err = o200kSplit.FindNextMatch(match); err != nil {
			return 0, errors.New("count local tokens")
		}
	}
	n, err := count(string(runes[segment:]))
	return total + n, err
}

// mayHaveLongPiece reports whether text can hold an o200k piece longer than
// tokenPieceChunkBytes. Every piece is a digit group of at most three, or a
// run of letters/marks with at most one leading and a three-byte contraction
// suffix of other runes, or a run of non-letter non-digit runes; so without a
// letter run or a non-letter non-digit run longer than the chunk minus that
// slack, no piece exceeds the chunk and the codec counts text unchanged.
func mayHaveLongPiece(text string) bool {
	if len(text) <= tokenPieceChunkBytes {
		return false
	}
	const slack = 8
	const (
		digit = iota
		letter
		other
	)
	class, run := digit, 0
	for _, r := range text {
		next := other
		switch {
		case unicode.IsLetter(r) || unicode.IsMark(r):
			next = letter
		case unicode.IsNumber(r):
			next = digit
		}
		if next != class || next == digit {
			class, run = next, 0
		}
		if run += utf8.RuneLen(r); class != digit && run > tokenPieceChunkBytes-slack {
			return true
		}
	}
	return false
}
