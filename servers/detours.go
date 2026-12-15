package servers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"

	box "github.com/getlantern/lantern-box"

	"github.com/getlantern/radiance/internal/tlsidentity"
)

// DetourOf returns the tag o dials through, or "" for none.
func DetourOf(o option.Outbound) string {
	if w, ok := o.Options.(option.DialerOptionsWrapper); ok {
		return w.TakeDialerOptions().Detour
	}
	return ""
}

// DetourChain returns the outbounds o dials through by detour, looked up in
// byTag and deepest first, so each can be created before the one that names
// it. It fails if a detour isn't in byTag or the chain loops.
func DetourChain(o option.Outbound, byTag map[string]option.Outbound) ([]option.Outbound, error) {
	var chain []option.Outbound
	seen := map[string]bool{o.Tag: true}
	for d := DetourOf(o); d != ""; {
		next, ok := byTag[d]
		if !ok {
			return nil, fmt.Errorf("outbound %q: detour %q not found", o.Tag, d)
		}
		if seen[d] {
			return nil, fmt.Errorf("outbound %q: detour %q loops", o.Tag, d)
		}
		seen[d] = true
		chain = append(chain, next)
		d = DetourOf(next)
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, nil
}

// WithDetours returns a copy of o that dials through copies of its detour
// chain, looked up in byTag, and those copies, deepest first. Each copy is
// tagged by its content (tag~hash), and points at the next by that tag, so a
// tag always names the same options: a server kept from an older config never
// clashes with a newer one that reuses a detour's tag for other options, and
// a detour whose options change is a new tag, which changes, and so rebuilds,
// every server that dials through it. o and byTag are not modified.
func WithDetours(o option.Outbound, byTag map[string]option.Outbound) (option.Outbound, []option.Outbound, error) {
	chain, err := DetourChain(o, byTag)
	if err != nil || len(chain) == 0 {
		return o, nil, err
	}
	ctx := box.Context(context.Background())
	detours := make([]option.Outbound, 0, len(chain))
	next := ""
	for _, d := range chain {
		cp, err := copyOutbound(ctx, d)
		if err != nil {
			return o, nil, fmt.Errorf("outbound %q: detour %q: %w", o.Tag, d.Tag, err)
		}
		setDetour(&cp, next)
		if cp.Tag, err = contentTag(ctx, d.Tag, cp); err != nil {
			return o, nil, fmt.Errorf("outbound %q: detour %q: %w", o.Tag, d.Tag, err)
		}
		if cp.Tag == o.Tag {
			return o, nil, fmt.Errorf("outbound %q: has its own detour's tag", o.Tag)
		}
		next = cp.Tag
		detours = append(detours, cp)
	}
	out, err := copyOutbound(ctx, o)
	if err != nil {
		return o, nil, fmt.Errorf("outbound %q: %w", o.Tag, err)
	}
	setDetour(&out, next)
	return out, detours, nil
}

// detourHashLen is the length of the hash a detour's tag ends with.
const detourHashLen = 12

// IsDetourTag reports whether tag has the shape of a server detour's:
// something, ~, then detourHashLen lowercase hex digits.
func IsDetourTag(tag string) bool {
	i := strings.LastIndex(tag, "~")
	if i < 0 || len(tag)-i-1 != detourHashLen {
		return false
	}
	for _, c := range tag[i+1:] {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// contentTag returns base~hash, hash naming d's content apart from its tag,
// as TLS verification normalizes it (WithTLSVerification), so a stored copy
// still matches.
func contentTag(ctx context.Context, base string, d option.Outbound) (string, error) {
	d.Tag = ""
	d.Options = tlsidentity.Options(d.Options)
	b, err := json.MarshalContext(ctx, &d)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return base + "~" + hex.EncodeToString(sum[:detourHashLen/2]), nil
}

// CheckDetours returns an error unless each of s's detours is tagged by its
// content, as WithDetours tags it, and the chain runs from s through each in
// turn. A detour's tag is all that lets it be created, reused or swept with
// its server, so one under any other tag, such as a selection group's, could
// take that outbound over.
func (s *Server) CheckDetours() error {
	if len(s.Detours) == 0 {
		return nil
	}
	out, ok := s.Options.(option.Outbound)
	if !ok {
		return fmt.Errorf("server %q: detours on a server that isn't an outbound", s.Tag)
	}
	ctx := box.Context(context.Background())
	next := ""
	for _, d := range s.Detours {
		if DetourOf(d) != next {
			return fmt.Errorf("server %q: detour %q doesn't continue the chain", s.Tag, d.Tag)
		}
		// At the last ~: the tag it was copied from may hold one too.
		i := strings.LastIndex(d.Tag, "~")
		if i < 0 {
			return fmt.Errorf("server %q: detour %q isn't tagged by its content", s.Tag, d.Tag)
		}
		base := d.Tag[:i]
		want, err := contentTag(ctx, base, d)
		if err != nil {
			return fmt.Errorf("server %q: detour %q: %w", s.Tag, d.Tag, err)
		}
		if d.Tag != want {
			return fmt.Errorf("server %q: detour %q isn't tagged by its content", s.Tag, d.Tag)
		}
		if d.Tag == out.Tag || d.Tag == s.Tag {
			return fmt.Errorf("server %q: has its own detour's tag", s.Tag)
		}
		next = d.Tag
	}
	if DetourOf(out) != next {
		return fmt.Errorf("server %q: doesn't dial through its detours", s.Tag)
	}
	return nil
}

// copyOutbound returns a deep copy of o, through its JSON.
func copyOutbound(ctx context.Context, o option.Outbound) (option.Outbound, error) {
	// A pointer: Outbound marshals its options only through one.
	b, err := json.MarshalContext(ctx, &o)
	if err != nil {
		return option.Outbound{}, err
	}
	return json.UnmarshalExtendedContext[option.Outbound](ctx, b)
}

func setDetour(o *option.Outbound, detour string) {
	if w, ok := o.Options.(option.DialerOptionsWrapper); ok {
		d := w.TakeDialerOptions()
		d.Detour = detour
		w.ReplaceDialerOptions(d)
	}
}
