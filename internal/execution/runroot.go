package execution

import (
	"context"
	"fmt"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/runstate"
)

// PreparedRunRoot is a per-run root an adapter's PrepareRunRoot hook made.
type PreparedRunRoot struct {
	Root *adapters.RunRoot
	// ID names the root: the dispatch's run identity, or a minted id.
	ID string
	// Minted reports that ID was minted for this dispatch alone, so the caller
	// deletes the root (RemoveRunRoot) when the dispatch ends. A root named by
	// a run identity is shared by the run's stages, and the run's end deletes it.
	Minted bool
}

// PrepareRunRoot prepares the per-run root of one spawn (ADR-022 § 8, § 22).
// The manager calls it for a stage and `nightgauge review` for a reviewer
// (#4537), so neither can start a CLI without what the root supplies. It
// returns nil for an adapter without the hook.
//
// The root is named by opts.RunID when that is a run identity. Otherwise an id
// is minted for it, which is never exported as NIGHTGAUGE_RUN_ID. When the hook
// refuses a dispatch with a minted id, whatever it had created is removed.
func PrepareRunRoot(ctx context.Context, runner adapters.SkillRunner, opts adapters.RunOptions, workspaceRoot string) (*PreparedRunRoot, error) {
	preparer, ok := runner.(adapters.RunRootPreparer)
	if !ok {
		return nil, nil
	}
	p := &PreparedRunRoot{ID: opts.RunID}
	if !runstate.IsIdentity(p.ID) {
		id, err := runstate.NewRunID()
		if err != nil {
			return nil, fmt.Errorf("per-run root for adapter %q: mint an id: %w", runner.Name(), err)
		}
		p.ID, p.Minted = id, true
	}
	machineDir, err := config.MachineConfigDir()
	if err != nil {
		return nil, fmt.Errorf("per-run root for adapter %q: resolve the machine-tier config directory: %w", runner.Name(), err)
	}
	p.Root, err = preparer.PrepareRunRoot(adapters.RunRootRequest{
		ID: p.ID, MachineConfigDir: machineDir, Run: opts, WorkspaceRoot: workspaceRoot, Context: ctx,
	})
	if err != nil {
		err = fmt.Errorf("dispatch refused for adapter %q: %w", runner.Name(), err)
		if p.Minted {
			if rmErr := RemoveRunRoot(p.ID); rmErr != nil {
				err = fmt.Errorf("%w (and its per-run root could not be deleted: %v)", err, rmErr)
			}
		}
		return nil, err
	}
	return p, nil
}

// RemoveRunRoot deletes the per-run root named id. A missing root is not an
// error, and adapters.RemoveOpenCodeRunRoot refuses anything that is not a
// root.
func RemoveRunRoot(id string) error {
	state, err := layout.StateHome()
	if err != nil {
		return fmt.Errorf("opencode run root: %w", err)
	}
	return adapters.RemoveOpenCodeRunRoot(state, id)
}
