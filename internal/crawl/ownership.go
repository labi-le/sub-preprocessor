package crawl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

type ownershipSnapshot struct {
	Private      privateFile
	CuratedNames map[string]bool
	CuratedURLs  map[string]struct{}
	Revisions    map[string][32]byte
}

// Ownership must come from the stored mark, never legacy-name adoption.
func readOwnership(privatePath string, curatedPaths []string) (ownershipSnapshot, error) {
	out := ownershipSnapshot{CuratedNames: make(map[string]bool), CuratedURLs: make(map[string]struct{}), Revisions: make(map[string][32]byte, len(curatedPaths)+1)}
	b, err := os.ReadFile(privatePath)
	if err != nil {
		return out, fmt.Errorf("read private ownership: %w", err)
	}
	if err = decodeOwnershipYAML(b, &out.Private, true); err != nil {
		return out, fmt.Errorf("invalid private ownership: %w", err)
	}
	if err = validatePrivate(out.Private); err != nil {
		return out, errors.New("invalid private source descriptors")
	}
	out.Revisions[privatePath] = sha256.Sum256(b)
	for _, path := range curatedPaths {
		b, err = os.ReadFile(path)
		if err != nil {
			return out, fmt.Errorf("read curated ownership: %w", err)
		}
		var pf privateFile
		if err = decodeOwnershipYAML(b, &pf, false); err != nil {
			return out, fmt.Errorf("invalid curated ownership: %w", err)
		}
		out.Revisions[path] = sha256.Sum256(b)
		for _, src := range pf.Subscriptions.Sources {
			if src.Name != "" {
				out.CuratedNames[src.Name] = true
			}
			if src.URL != "" {
				out.CuratedURLs[src.URL] = struct{}{}
			}
		}
	}
	return out, nil
}

func decodeOwnershipYAML(b []byte, pf *privateFile, strict bool) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var node yaml.Node
	if err := dec.Decode(&node); err != nil {
		return fmt.Errorf("decode ownership: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("multiple YAML documents")
	}
	if len(node.Content) != 1 || node.Content[0].Kind != yaml.MappingNode {
		return errors.New("ownership document must be a mapping")
	}
	if err := validateOwnershipNode(node.Content[0], strict, 0); err != nil {
		return err
	}
	if err := node.Decode(pf); err != nil {
		return fmt.Errorf("decode ownership fields: %w", err)
	}
	return nil
}

func validateOwnershipNode(node *yaml.Node, strict bool, level int) error {
	if node.Kind == yaml.AliasNode {
		if strict {
			return errors.New("private ownership aliases are unsupported")
		}
		return nil
	}
	switch node.Kind {
	case yaml.MappingNode:
		return validateOwnershipMapping(node, strict, level)
	case yaml.SequenceNode:
		for _, child := range node.Content {
			if strict && (level != ownershipSequenceLevel || child.Kind != yaml.MappingNode) {
				return errors.New("private source must be a mapping")
			}
			if err := validateOwnershipNode(child, strict, ownershipSourceLevel); err != nil {
				return err
			}
		}
	case yaml.DocumentNode, yaml.ScalarNode, yaml.AliasNode:
	}
	return nil
}

const (
	ownershipPairWidth     = 2
	ownershipSequenceLevel = 2
	ownershipSourceLevel   = 3
	sourceLockRetry        = 10 * time.Millisecond
)

func validateOwnershipMapping(node *yaml.Node, strict bool, level int) error {
	seen := make(map[string]struct{}, len(node.Content)/ownershipPairWidth)
	for i := 0; i < len(node.Content); i += ownershipPairWidth {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode {
			return errors.New("ownership mapping keys must be scalar")
		}
		if _, exists := seen[key.Value]; exists {
			return errors.New("duplicate ownership mapping key")
		}
		seen[key.Value] = struct{}{}
		nextLevel := -1
		if strict {
			var err error
			nextLevel, err = ownershipFieldLevel(key.Value, value.Kind, level)
			if err != nil {
				return err
			}
		}
		if err := validateOwnershipNode(value, strict, nextLevel); err != nil {
			return err
		}
	}
	if strict && (level == 0 || level == 1) && len(seen) != 1 {
		return errors.New("private sources missing")
	}
	return nil
}

func ownershipFieldLevel(key string, kind yaml.Kind, level int) (int, error) {
	switch level {
	case 0:
		if key != "subscriptions" || kind != yaml.MappingNode {
			return 0, errors.New("invalid private subscriptions mapping")
		}
		return 1, nil
	case 1:
		if key != "sources" || kind != yaml.SequenceNode {
			return 0, errors.New("invalid private sources sequence")
		}
		return ownershipSequenceLevel, nil
	case ownershipSourceLevel:
		switch key {
		case "name", "url", "body", "feed", "managed", "hwid":
		default:
			return 0, errors.New("unknown private source field")
		}
		if kind != yaml.ScalarNode {
			return 0, errors.New("private source fields must be scalar")
		}
		return -1, nil
	default:
		return 0, errors.New("invalid private ownership nesting")
	}
}

func (s ownershipSnapshot) unchanged() error {
	for path, revision := range s.Revisions {
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reread source ownership: %w", err)
		}
		if sha256.Sum256(b) != revision {
			return errors.New("source ownership changed; replan required")
		}
	}
	return nil
}

// Operators must stop the crawler or take this lock; rereading cannot make rename a CAS.
func withSourceWriteLock(ctx context.Context, statePath string, fn func() error) (result error) {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("source lock context: %w", err)
	}
	if statePath == "" {
		return fn()
	}
	f, err := os.OpenFile(statePath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open source lock: %w", err)
	}
	defer f.Close()
	for {
		if err = ctx.Err(); err != nil {
			return fmt.Errorf("source lock context: %w", err)
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("acquire source lock: %w", err)
		}
		timer := time.NewTimer(sourceLockRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("wait for source lock: %w", ctx.Err())
		case <-timer.C:
		}
	}
	defer func() {
		if unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); unlockErr != nil {
			result = errors.Join(result, fmt.Errorf("release source lock: %w", unlockErr))
		}
	}()
	if err = ctx.Err(); err != nil {
		return fmt.Errorf("source lock context: %w", err)
	}
	return fn()
}
