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

func manifestBody(t *testing.T, model string, contents ...string) []byte {
	t.Helper()
	messages := make([]map[string]string, 0, len(contents))
	for _, content := range contents {
		messages = append(messages, map[string]string{"role": "user", "content": content})
	}
	body, err := json.Marshal(map[string]any{
		"model":          model,
		"messages":       messages,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return body
}

func fullBlock(seed byte) string { return fullBlockPrefix + digestString(seed) }
func tailBlock(seed byte) string { return tailBlockPrefix + digestString(seed) }

func TestParseManifestWithTail(t *testing.T) {
	body := manifestBody(t, "qwen", fullBlock(1), fullBlock(2), tailBlock(3))
	parsed, ok := parseManifest(body, 4, 10)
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
	body := manifestBody(t, "qwen", fullBlock(1), fullBlock(2))
	if _, ok := parseManifest(body, 4, 8); !ok {
		t.Fatalf("expected a valid manifest without tail")
	}
}

func TestParseManifestShorterThanOneBlock(t *testing.T) {
	body := manifestBody(t, "qwen", tailBlock(1))
	parsed, ok := parseManifest(body, 4, 2)
	if !ok {
		t.Fatalf("expected a valid manifest")
	}
	if len(parsed.full) != 0 {
		t.Fatalf("expected no full blocks, got %d", len(parsed.full))
	}
}

func TestParseManifestRejects(t *testing.T) {
	cases := []struct {
		name         string
		body         []byte
		blockSize    int
		promptTokens int
	}{
		{
			name:         "block count mismatch",
			body:         manifestBody(t, "qwen", fullBlock(1), fullBlock(2)),
			blockSize:    4,
			promptTokens: 12,
		},
		{
			name:         "missing tail for partial block",
			body:         manifestBody(t, "qwen", fullBlock(1), fullBlock(2)),
			blockSize:    4,
			promptTokens: 10,
		},
		{
			name:         "unexpected tail for exact blocks",
			body:         manifestBody(t, "qwen", fullBlock(1), fullBlock(2), tailBlock(3)),
			blockSize:    4,
			promptTokens: 8,
		},
		{
			name:         "full block after tail",
			body:         manifestBody(t, "qwen", tailBlock(1), fullBlock(2)),
			blockSize:    4,
			promptTokens: 10,
		},
		{
			name:         "duplicate tail",
			body:         manifestBody(t, "qwen", tailBlock(1), tailBlock(2)),
			blockSize:    4,
			promptTokens: 6,
		},
		{
			name:         "content is not a digest",
			body:         manifestBody(t, "qwen", "hello"),
			blockSize:    4,
			promptTokens: 8,
		},
		{
			name:         "digest of wrong length",
			body:         manifestBody(t, "qwen", fullBlockPrefix+"AAAA"),
			blockSize:    4,
			promptTokens: 8,
		},
		{
			name:         "digest is not base64url",
			body:         manifestBody(t, "qwen", fullBlockPrefix+"****"),
			blockSize:    4,
			promptTokens: 8,
		},
		{
			name:         "non user role",
			body:         []byte(`{"model":"qwen","messages":[{"role":"system","content":"` + fullBlock(1) + `"}]}`),
			blockSize:    4,
			promptTokens: 8,
		},
		{
			name:         "missing model",
			body:         []byte(`{"messages":[{"role":"user","content":"` + fullBlock(1) + `"}]}`),
			blockSize:    4,
			promptTokens: 8,
		},
		{
			name:         "missing messages",
			body:         []byte(`{"model":"qwen"}`),
			blockSize:    4,
			promptTokens: 8,
		},
		{
			name:         "non positive block size",
			body:         manifestBody(t, "qwen", fullBlock(1), fullBlock(2)),
			blockSize:    0,
			promptTokens: 8,
		},
		{
			name:         "negative prompt tokens",
			body:         manifestBody(t, "qwen", fullBlock(1), fullBlock(2)),
			blockSize:    4,
			promptTokens: -1,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, ok := parseManifest(testCase.body, testCase.blockSize, testCase.promptTokens); ok {
				t.Fatalf("expected the manifest to be rejected")
			}
		})
	}
}
