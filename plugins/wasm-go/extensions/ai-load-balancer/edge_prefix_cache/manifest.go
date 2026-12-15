package edge_prefix_cache

import (
	"encoding/base64"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

const (
	// Protocol values carried by X-Edge-Cloud-Protocol.
	protocolV1 = "edge-cloud-prefix-v1"
	protocolV2 = "edge-cloud-prefix-v2"

	// Header names as they appear on the wire. Host calls use the lowercase
	// form because Envoy stores header names lowercased.
	headerProtocol  = "x-edge-cloud-protocol"
	headerRequestID = "x-edge-cloud-request-id"
	headerHitBlocks = "x-edge-cloud-prefix-hit-blocks"

	// Body object that describes the digest chain: block size, prompt length
	// and the optional usage execution budget.
	edgeCloudField = "lwd_edge_cloud"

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

// edgeCloudOptions reads the lwd_edge_cloud body object: the block size and
// prompt length that describe the digest chain, plus the optional usage
// execution budget. ok is false when the object is missing or carries a field
// the cloud would reject.
func edgeCloudOptions(body []byte) (blockSize, promptTokens int, ok bool) {
	options := gjson.GetBytes(body, edgeCloudField)
	if !options.Exists() || !options.IsObject() {
		return 0, 0, false
	}
	for name := range options.Map() {
		switch name {
		case "block_size", "prompt_tokens", "usage_execution_timeout_ms":
		default:
			return 0, 0, false
		}
	}
	blockSize, ok = jsonInt(options.Get("block_size"))
	if !ok || blockSize <= 0 {
		return 0, 0, false
	}
	promptTokens, ok = jsonInt(options.Get("prompt_tokens"))
	if !ok || promptTokens < 0 {
		return 0, 0, false
	}
	if budget := options.Get("usage_execution_timeout_ms"); budget.Exists() {
		if value, valid := jsonInt(budget); !valid || value <= 0 {
			return 0, 0, false
		}
	}
	return blockSize, promptTokens, true
}

// jsonInt accepts only plain JSON integers, mirroring the cloud parser. The
// accepted range is the int64 range strconv.Atoi enforces, which is also the
// cloud's upper bound; a value outside it makes the policy keep the default
// load balancing decision instead of routing on an option the cloud rejects.
func jsonInt(value gjson.Result) (int, bool) {
	if !value.Exists() || value.Type != gjson.Number {
		return 0, false
	}
	parsed, err := strconv.Atoi(value.Raw)
	if err != nil {
		return 0, false
	}
	return parsed, true
}

// parseManifest reads the digest chain from an edge-cloud request body and
// validates it against the block size and prompt length the edge declared in
// lwd_edge_cloud. ok is false when the request is not a well-formed manifest,
// in which case the caller must keep the default load balancing decision.
//
// The digests are already chained by the edge hasher (each one covers every
// block before it), so they are used as opaque keys and never re-chained.
func parseManifest(body []byte) (manifest, bool) {
	blockSize, promptTokens, ok := edgeCloudOptions(body)
	if !ok {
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
