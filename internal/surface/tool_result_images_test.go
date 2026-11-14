package surface_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/codex"
	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/surface"
)

// TestToolResultImageFollowsCatalogueImageInput pins R2-6 through the surface.
// The same history (a Read result carrying a PNG) goes to gpt-5.5 twice: with
// the live catalogue's image input the upstream function_call_output carries
// an input_image; after the catalogue reports gpt-5.5 as text-only
// (input_modalities ["text"]), it carries the one-line note and no base64, so
// a text-only target cannot 400 every later turn.
func TestToolResultImageFollowsCatalogueImageInput(t *testing.T) {
	body := `{"model":"gpt-pro","max_tokens":64,"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[
 {"role":"user","content":"look"},
 {"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"a.png"}}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}
]}`
	for _, test := range []struct {
		name          string
		supportsImage bool
		want, absent  string
	}{
		{"image capable", true, `"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="`, "image omitted"},
		{"text only", false, `"output":"[image omitted: the selected model does not accept image input]"`, "iVBORw0KGgo"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			var upstream string
			capture := func(_ context.Context, request codex.ResponsesRequest) (surface.FrameStream, error) {
				mu.Lock()
				upstream = string(request.Body)
				mu.Unlock()
				return &sliceStream{frames: textFrames("ok", 5, 1)}, nil
			}
			catalogs := testCatalogs()
			catalogs[credentials.Pro][0].SupportsImage = test.supportsImage
			h := newHarnessWith(t, testConfig(), catalogs, map[credentials.Subscription]surface.StreamResponses{credentials.Pro: capture, credentials.Enterprise: capture})
			response := h.request(http.MethodPost, "/anthropic/v1/messages", []byte(body))
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			mu.Lock()
			defer mu.Unlock()
			if !strings.Contains(upstream, test.want) || strings.Contains(upstream, test.absent) {
				t.Fatalf("upstream=%s", upstream)
			}
		})
	}
}
