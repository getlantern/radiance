package servers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"

	box "github.com/getlantern/lantern-box"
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
// it. The chain ends at a hop with no detour, or at one whose tag is in ends,
// which isn't included: an outbound that is in the box anyway. It fails if a
// detour is in neither or the chain loops.
func DetourChain(o option.Outbound, byTag map[string]option.Outbound, ends map[string]bool) ([]option.Outbound, error) {
	var chain []option.Outbound
	seen := map[string]bool{o.Tag: true}
	for d := DetourOf(o); d != "" && !ends[d]; {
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
// chain, looked up in byTag and ending as DetourChain's does at a tag in ends,
// and those copies, deepest first. Each copy is
// tagged by its content (tag~hash), and points at the next by that tag, so a
// tag always names the same options: a server kept from an older config never
// clashes with a newer one that reuses a detour's tag for other options, and
// a detour whose options change is a new tag, which changes, and so rebuilds,
// every server that dials through it. o and byTag are not modified.
func WithDetours(o option.Outbound, byTag map[string]option.Outbound, ends map[string]bool) (option.Outbound, []option.Outbound, error) {
	chain, err := DetourChain(o, byTag, ends)
	if err != nil || len(chain) == 0 {
		return o, nil, err
	}
	ctx := box.Context(context.Background())
	detours := make([]option.Outbound, 0, len(chain))
	// The deepest hop keeps any detour to an outbound in ends.
	next := DetourOf(chain[0])
	for _, d := range chain {
		cp, err := copyOutbound(ctx, d)
		if err != nil {
			return o, nil, fmt.Errorf("outbound %q: detour %q: %w", o.Tag, d.Tag, err)
		}
		setDetour(&cp, next)
		cp.Tag = ""
		b, err := json.MarshalContext(ctx, &cp)
		if err != nil {
			return o, nil, fmt.Errorf("outbound %q: detour %q: %w", o.Tag, d.Tag, err)
		}
		sum := sha256.Sum256(b)
		cp.Tag = d.Tag + "~" + hex.EncodeToString(sum[:6])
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
