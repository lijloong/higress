package edge_prefix_cache

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func digestString(seed byte) string {
	raw := make([]byte, digestSize)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func bodyWith(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return body
}

func userMessages(contents ...string) []map[string]string {
	messages := make([]map[string]string, 0, len(contents))
	for _, content := range contents {
		messages = append(messages, map[string]string{"role": "user", "content": content})
	}
	return messages
}

func edgeCloud(blockSize, promptTokens int) map[string]any {
	return map[string]any{"block_size": blockSize, "prompt_tokens": promptTokens}
}

func manifestBody(t *testing.T, model string, blockSize, promptTokens int, contents ...string) []byte {
	t.Helper()
	return bodyWith(t, map[string]any{
		"model":          model,
		"messages":       userMessages(contents...),
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		edgeCloudField:   edgeCloud(blockSize, promptTokens),
	})
}

func fullBlock(seed byte) string { return fullBlockPrefix + digestString(seed) }
func tailBlock(seed byte) string { return tailBlockPrefix + digestString(seed) }

func TestParseManifestWithTail(t *testing.T) {
	body := manifestBody(t, "qwen", 4, 10, fullBlock(1), fullBlock(2), tailBlock(3))
	parsed, ok := parseManifest(body)
	if !ok {
		t.Fatalf("expected a valid manifest")
	}
	if parsed.model != "qwen" || parsed.blockSize != 4 {
		t.Fatalf("unexpected manifest metadata: %+v", parsed)
	}
	if len(parsed.full) != 2 {
		t.Fatalf("expected 2 full blocks, got %d", len(parsed.full))
	}
}

func TestParseManifestExactBlocks(t *testing.T) {
	body := manifestBody(t, "qwen", 4, 8, fullBlock(1), fullBlock(2))
	if _, ok := parseManifest(body); !ok {
		t.Fatalf("expected a valid manifest without tail")
	}
}

func TestParseManifestShorterThanOneBlock(t *testing.T) {
	body := manifestBody(t, "qwen", 4, 2, tailBlock(1))
	parsed, ok := parseManifest(body)
	if !ok {
		t.Fatalf("expected a valid manifest")
	}
	if len(parsed.full) != 0 {
		t.Fatalf("expected no full blocks, got %d", len(parsed.full))
	}
}

func TestParseManifestAcceptsUsageExecutionBudget(t *testing.T) {
	body := bodyWith(t, map[string]any{
		"model":    "qwen",
		"messages": userMessages(fullBlock(1), fullBlock(2)),
		edgeCloudField: map[string]any{
			"block_size":                 4,
			"prompt_tokens":              8,
			"usage_execution_timeout_ms": 1800000,
		},
	})
	if _, ok := parseManifest(body); !ok {
		t.Fatalf("expected the optional usage budget to be accepted")
	}
}

func TestParseManifestRejects(t *testing.T) {
	cases := []struct {
		name string
		body []byte
	}{
		{
			name: "block count mismatch",
			body: manifestBody(t, "qwen", 4, 12, fullBlock(1), fullBlock(2)),
		},
		{
			name: "missing tail for partial block",
			body: manifestBody(t, "qwen", 4, 10, fullBlock(1), fullBlock(2)),
		},
		{
			name: "unexpected tail for exact blocks",
			body: manifestBody(t, "qwen", 4, 8, fullBlock(1), fullBlock(2), tailBlock(3)),
		},
		{
			name: "full block after tail",
			body: manifestBody(t, "qwen", 4, 10, tailBlock(1), fullBlock(2)),
		},
		{
			name: "duplicate tail",
			body: manifestBody(t, "qwen", 4, 6, tailBlock(1), tailBlock(2)),
		},
		{
			name: "content is not a digest",
			body: manifestBody(t, "qwen", 4, 8, "hello"),
		},
		{
			name: "digest of wrong length",
			body: manifestBody(t, "qwen", 4, 8, fullBlockPrefix+"AAAA"),
		},
		{
			name: "digest is not base64url",
			body: manifestBody(t, "qwen", 4, 8, fullBlockPrefix+"****"),
		},
		{
			name: "non user role",
			body: bodyWith(t, map[string]any{
				"model":        "qwen",
				"messages":     []map[string]string{{"role": "system", "content": fullBlock(1)}},
				edgeCloudField: edgeCloud(4, 8),
			}),
		},
		{
			name: "missing model",
			body: bodyWith(t, map[string]any{
				"messages":     userMessages(fullBlock(1)),
				edgeCloudField: edgeCloud(4, 8),
			}),
		},
		{
			name: "missing messages",
			body: bodyWith(t, map[string]any{
				"model":        "qwen",
				edgeCloudField: edgeCloud(4, 8),
			}),
		},
		{
			name: "missing lwd_edge_cloud",
			body: bodyWith(t, map[string]any{
				"model":    "qwen",
				"messages": userMessages(fullBlock(1), fullBlock(2)),
			}),
		},
		{
			name: "lwd_edge_cloud is not an object",
			body: bodyWith(t, map[string]any{
				"model":        "qwen",
				"messages":     userMessages(fullBlock(1), fullBlock(2)),
				edgeCloudField: []any{4, 8},
			}),
		},
		{
			name: "unknown lwd_edge_cloud field",
			body: bodyWith(t, map[string]any{
				"model":    "qwen",
				"messages": userMessages(fullBlock(1), fullBlock(2)),
				edgeCloudField: map[string]any{
					"block_size":    4,
					"prompt_tokens": 8,
					"hit_blocks":    1,
				},
			}),
		},
		{
			name: "missing block size",
			body: bodyWith(t, map[string]any{
				"model":        "qwen",
				"messages":     userMessages(fullBlock(1), fullBlock(2)),
				edgeCloudField: map[string]any{"prompt_tokens": 8},
			}),
		},
		{
			name: "missing prompt tokens",
			body: bodyWith(t, map[string]any{
				"model":        "qwen",
				"messages":     userMessages(fullBlock(1), fullBlock(2)),
				edgeCloudField: map[string]any{"block_size": 4},
			}),
		},
		{
			name: "non positive block size",
			body: manifestBody(t, "qwen", 0, 8, fullBlock(1), fullBlock(2)),
		},
		{
			name: "negative prompt tokens",
			body: manifestBody(t, "qwen", 4, -1, fullBlock(1), fullBlock(2)),
		},
		{
			name: "block size is not an integer",
			body: bodyWith(t, map[string]any{
				"model":        "qwen",
				"messages":     userMessages(fullBlock(1), fullBlock(2)),
				edgeCloudField: map[string]any{"block_size": 4.5, "prompt_tokens": 8},
			}),
		},
		{
			name: "block size is a string",
			body: bodyWith(t, map[string]any{
				"model":        "qwen",
				"messages":     userMessages(fullBlock(1), fullBlock(2)),
				edgeCloudField: map[string]any{"block_size": "4", "prompt_tokens": 8},
			}),
		},
		{
			name: "usage budget is zero",
			body: bodyWith(t, map[string]any{
				"model":    "qwen",
				"messages": userMessages(fullBlock(1), fullBlock(2)),
				edgeCloudField: map[string]any{
					"block_size":                 4,
					"prompt_tokens":              8,
					"usage_execution_timeout_ms": 0,
				},
			}),
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, ok := parseManifest(testCase.body); ok {
				t.Fatalf("expected the manifest to be rejected")
			}
		})
	}
}
