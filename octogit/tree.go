package octogit

import (
	"context"
	"fmt"
	"slices"
)

// VerifyTree walks top-down from root (requiring root.Pin != "") along path
// through delegations/ pins, accumulating inherited keys and returning each hop and the leaf key set.
func VerifyTree(ctx context.Context, root Config, rootRev string, path []string, open RepoOpener) ([]Hop, Keys, error) {
	if root.Pin == "" {
		return nil, nil, fmt.Errorf("%w: root.Pin is required for VerifyTree", ErrPinMismatch)
	}
	if len(path) > 0 && open == nil {
		return nil, nil, fmt.Errorf("RepoOpener is required when path is non-empty")
	}

	res, err := Verify(ctx, root, "", rootRev)
	if err != nil {
		return nil, nil, fmt.Errorf("verifying root: %w", err)
	}

	hops := make([]Hop, 0, 1+len(path))
	hops = append(hops, Hop{
		Label: "root",
		Pin:   res.Pin,
		SHA:   res.Commit.SHA,
	})

	inherited := mergeKeys(res.Keys, root.Inherited)
	curCfg := root
	curRev := res.Commit.SHA

	for _, label := range path {
		delegs, err := LoadDelegations(ctx, curCfg, curRev)
		if err != nil {
			return nil, nil, fmt.Errorf("loading delegations at %s: %w", curRev, err)
		}

		var found *Delegation
		for i := range delegs {
			if delegs[i].Label == label {
				found = &delegs[i]
				break
			}
		}
		if found == nil {
			return nil, nil, fmt.Errorf("%w: delegation %q not found at %s", ErrPinMismatch, label, curRev)
		}
		if found.Pin == "" {
			return nil, nil, fmt.Errorf("%w: delegation %q has empty signers_hash", ErrPinMismatch, label)
		}

		childCfg, childRev, err := open(ctx, *found)
		if err != nil {
			return nil, nil, fmt.Errorf("opening delegation %q: %w", label, err)
		}
		childCfg.Pin = found.Pin
		childCfg.Inherited = slices.Clone(inherited)
		if childCfg.Now == nil {
			childCfg.Now = root.Now
		}

		childRes, err := Verify(ctx, childCfg, "", childRev)
		if err != nil {
			return nil, nil, fmt.Errorf("verifying delegation %q: %w", label, err)
		}

		hops = append(hops, Hop{
			Label: label,
			Pin:   childRes.Pin,
			SHA:   childRes.Commit.SHA,
		})
		inherited = mergeKeys(childRes.Keys, inherited)
		curCfg = childCfg
		curRev = childRes.Commit.SHA
	}

	return hops, inherited, nil
}
