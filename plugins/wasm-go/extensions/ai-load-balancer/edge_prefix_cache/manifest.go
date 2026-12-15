package edge_prefix_cache

import (
	"encoding/base64"
	"strings"

	"github.com/tidwall/gjson"
)

const (
	// Protocol values carried by X-Edge-Cloud-Protocol.
	protocolV1 = "edge-cloud-prefix-v1"
	protocolV2 = "edge-cloud-prefix-v2"

	// Header names as they appear on the wire. Host calls use the lowercase
	// form because Envoy stores header names lowercased.
	headerProtocol     = "x-edge-cloud-protocol"
	headerRequestID    = "x-edge-cloud-request-id"
	headerBlockSize    = "x-edge-cloud-block-size"
	headerPromptTokens = "x-edge-cloud-prompt-tokens"
	headerHitBlocks    = "x-edge-cloud-prefix-hit-blocks"
	headerInstanceID   = "x-edge-cloud-instance-id"

	// Digest prefixes of the edge-cloud wire protocol: full blocks carry
	// "ecb1:", the single trailing partial block carries "ect1:".
	fullBlockPrefix = "ecb1:"
	tailBlockPrefix = "ect1:"

	digestSize = 32
)

// manifest is the validated block digest chain of one edge-cloud request.
type manifest struct {
	model     string
	blockSize int
	full      [][]byte
}

func decodeDigest(value string) ([]byte, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) != digestSize {
		return nil, false
	}
	return raw, true
}

// parseManifest reads the digest chain from an edge-cloud request body and
// validates it against the block size and prompt length the edge declared.
// ok is false when the request is not a well-formed manifest, in which case
// the caller must keep the default load balancing decision.
//
// The digests are already chained by the edge hasher (each one covers every
// block before it), so they are used as opaque keys and never re-chained.
func parseManifest(body []byte, blockSize, promptTokens int) (manifest, bool) {
	if blockSize <= 0 || promptTokens < 0 {
		return manifest{}, false
	}
	model := gjson.GetBytes(body, "model").String()
	if model == "" {
		return manifest{}, false
	}
	messages := gjson.GetBytes(body, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return manifest{}, false
	}
	entries := messages.Array()

	full := make([][]byte, 0, len(entries))
	tailSeen := false
	for index, message := range entries {
		if message.Get("role").String() != "user" {
			return manifest{}, false
		}
		content := message.Get("content")
		if !content.Exists() || content.Type != gjson.String {
			return manifest{}, false
		}
		value := content.String()
		switch {
		case strings.HasPrefix(value, fullBlockPrefix):
			if tailSeen {
				return manifest{}, false
			}
			digest, ok := decodeDigest(value[len(fullBlockPrefix):])
			if !ok {
				return manifest{}, false
			}
			full = append(full, digest)
		case strings.HasPrefix(value, tailBlockPrefix):
			// The tail block never takes part in the cloud hit search.
			if tailSeen || index != len(entries)-1 {
				return manifest{}, false
			}
			if _, ok := decodeDigest(value[len(tailBlockPrefix):]); !ok {
				return manifest{}, false
			}
			tailSeen = true
		default:
			return manifest{}, false
		}
	}

	if len(full) != promptTokens/blockSize {
		return manifest{}, false
	}
	if tailSeen != (promptTokens%blockSize != 0) {
		return manifest{}, false
	}
	return manifest{model: model, blockSize: blockSize, full: full}, true
}
