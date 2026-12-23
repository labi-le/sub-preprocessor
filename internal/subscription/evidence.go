package subscription

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"domains.lst/sub-preprocessor/internal/fetch"
	"domains.lst/sub-preprocessor/internal/ioutil"
)

type DecodeState uint8

const (
	DecodeInvalid DecodeState = iota
	DecodeComplete
	DecodeEmpty
	DecodeIncomplete
)

type DecodeEvidence struct {
	State   DecodeState
	Unknown int
}

func NormalizeWithEvidence(body []byte) ([]byte, DecodeEvidence) {
	var evidence DecodeEvidence
	out := normalize(body, &evidence, true)
	return out, evidence
}

func LoadWithEvidence(ctx context.Context, rawURL fetch.SubscriptionURL, hwid string) ([]byte, DecodeEvidence, error) {
	return loadEvidence(ctx, rawURL, hwid, true)
}

// NormalizeForParsing requires the caller to fold Parse rejections into evidence.
func NormalizeForParsing(body []byte) ([]byte, DecodeEvidence) {
	var evidence DecodeEvidence
	out := normalize(body, &evidence, false)
	return out, evidence
}

// LoadForParsing requires the caller to fold Parse rejections into evidence.
func LoadForParsing(ctx context.Context, rawURL fetch.SubscriptionURL, hwid string) ([]byte, DecodeEvidence, error) {
	return loadEvidence(ctx, rawURL, hwid, false)
}

func loadEvidence(ctx context.Context, rawURL fetch.SubscriptionURL, hwid string, validate bool) ([]byte, DecodeEvidence, error) {
	body, err := fetchBytes(ctx, rawURL, MaxSubscriptionSize, fetch.FileTypeRaw, hwid)
	if err != nil {
		return nil, DecodeEvidence{State: DecodeInvalid, Unknown: 1}, fmt.Errorf("fetch subscription: %w", err)
	}
	var evidence DecodeEvidence
	out := normalize(body, &evidence, validate)
	return out, evidence, nil
}

func normalize(body []byte, evidence *DecodeEvidence, validate bool) []byte {
	body = bytes.TrimSpace(body)
	if converted, ok := maybeXrayJSONEvidence(body, evidence); ok {
		return converted
	}
	if bytes.Contains(body, doubleSlash) {
		if evidence != nil && (len(body) == 0 || (body[0] != '[' && body[0] != '{')) {
			*evidence = uriListEvidence(body, validate)
		}
		return body
	}
	if len(body) == 0 {
		if evidence != nil {
			*evidence = DecodeEvidence{State: DecodeEmpty}
		}
		return body
	}
	if body[0] == '[' || body[0] == '{' {
		return body
	}
	return normalizeBase64(body, evidence, validate)
}

func normalizeBase64(body []byte, evidence *DecodeEvidence, validate bool) []byte {
	s := stripWhitespace(ioutil.UnsafeString(body))
	decoded, ok := decodeBase64Tolerant(s)
	if !ok {
		return body
	}
	decoded = bytes.TrimSpace(decoded)
	if converted, convOK := maybeXrayJSONEvidence(decoded, evidence); convOK {
		return converted
	}
	if bytes.Contains(decoded, doubleSlash) {
		if evidence != nil && decoded[0] != '[' && decoded[0] != '{' {
			*evidence = uriListEvidence(decoded, validate)
		}
		return decoded
	}
	if len(decoded) == 0 && evidence != nil {
		*evidence = DecodeEvidence{State: DecodeEmpty}
	}
	return body
}

func uriListEvidence(body []byte, validate bool) DecodeEvidence {
	ev := DecodeEvidence{State: DecodeComplete}
	valid := false
	for len(body) > 0 {
		end := bytes.IndexByte(body, '\n')
		if end < 0 {
			end = len(body)
		}
		line := bytes.TrimSpace(body[:end])
		body = body[min(end+1, len(body)):]
		if len(line) == 0 {
			continue
		}
		s := ioutil.UnsafeString(line)
		if line[0] == '#' || !strings.Contains(s, "://") {
			ev.Unknown++
			continue
		}
		if !validate {
			valid = true
			continue
		}
		if _, ok := parseNode(s); !ok {
			ev.Unknown++
		} else {
			valid = true
		}
	}
	if ev.Unknown > 0 {
		ev.State = DecodeIncomplete
		if !valid {
			ev.State = DecodeInvalid
		}
	}
	return ev
}
