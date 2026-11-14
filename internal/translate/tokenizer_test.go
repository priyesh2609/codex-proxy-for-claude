package translate

import (
	"strings"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/canonical"
	"github.com/tiktoken-go/tokenizer"
)

// tokenizerFixtures are ordinary inputs, every piece at or below the chunk
// bound (runs up to 1000 bytes), whose counts must match the unmodified o200k
// codec exactly.
var tokenizerFixtures = []string{
	"",
	"The quick brown fox jumps over the lazy dog. It's 2026 and we'll ship v1.2.3!",
	strings.Repeat("Claude Code sends long conversations; the proxy estimates their size locally.\n\n", 400),
	`{"instructions":"sys","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello\nworld \"quoted\" 😀 日本語テキスト"}]}],"tools":[{"type":"function","name":"Read","parameters":{"type":"object"}}]}`,
	"func main() {\n\tfor i := 0; i < 10; i++ {\n\t\tfmt.Println(i)\n\t}\n}\n" + strings.Repeat("    ", 200) + "end",
	strings.Repeat("ab", 500) + " " + strings.Repeat("=", 1000) + strings.Repeat(" ", 1000) + "x" + strings.Repeat("\n", 1000) + strings.Repeat("é", 500),
	"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==" + strings.Repeat("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo", 100),
}

func TestCountO200kMatchesCodecOnOrdinaryText(t *testing.T) {
	codec, err := tokenizer.Get(tokenizer.O200kBase)
	if err != nil {
		t.Fatal(err)
	}
	for i, text := range tokenizerFixtures {
		want, err := codec.Count(text)
		if err != nil {
			t.Fatal(err)
		}
		got, err := countO200k(text)
		if err != nil || got != want {
			t.Fatalf("fixture %d: count=%d err=%v, want %d (unchunked codec)", i, got, err, want)
		}
	}
}

// One 1 MiB run of a single character is one pre-tokenized piece; the o200k
// merge loop is quadratic in piece length (40K 'x' took 640 ms, 900K over five
// minutes), so pieces are encoded in bounded chunks.
func TestCountLocalTokensBoundsPathologicalRun(t *testing.T) {
	timed := func(size int) (int64, time.Duration) {
		t.Helper()
		request := canonical.Request{Model: "gpt", Messages: []canonical.Message{{Role: "user",
			Parts: []canonical.Part{{Kind: canonical.PartText, Text: strings.Repeat("x", size)}}}}}
		start := time.Now()
		count, err := CountLocalTokens(request)
		if err != nil || count <= 0 {
			t.Fatalf("size %d: count=%d err=%v", size, count, err)
		}
		return count, time.Since(start)
	}
	// Scaling, not wall time, so the check holds under -race and on slow
	// machines: 4x the input costs about 4x when linear; the quadratic merge
	// cost 16x (40K chars 640 ms, 900K over five minutes).
	_, quarter := timed(1 << 18)
	count, full := timed(1 << 20)
	if full > 10*quarter+50*time.Millisecond {
		t.Fatalf("1 MiB run took %v vs %v for 256 KiB: work is not bounded linearly", full, quarter)
	}
	// Chunks of a long piece are counted like the piece's own leading chunk.
	chunk, err := countO200k(strings.Repeat("x", tokenPieceChunkBytes))
	if err != nil || count < int64(chunk)*int64((1<<20)/tokenPieceChunkBytes) {
		t.Fatalf("count=%d, want at least %d per %d-byte chunk", count, chunk, tokenPieceChunkBytes)
	}
}
