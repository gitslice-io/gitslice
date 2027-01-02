package engine

import (
	buildexec "gitslice.io/gitslice/build/exec"
	"gitslice.io/gitslice/build/graph"
)

// planExecutionPhases returns topological execution waves from plan without
// reordering across dependency boundaries so inter-target AllDeps() (such as
// build -> compile/test or compile -> compile) are strictly preserved.
func planExecutionPhases(plan *graph.PlanResult) [][]*graph.PlannedAction {
	if plan == nil {
		return nil
	}
	return plan.Waves
}

type waveUnit struct {
	strategy buildexec.BatchStrategy
	batch    buildexec.Batch
}

// groupWaveUnits delegates wave batching to registered language BatchStrategies
// without hardcoding any language checks inside build/engine. Actions requesting
// live OS dependency tracing (TraceVFS) always execute individually so each
// target's syscall trace is isolated to that target.
func groupWaveUnits(wave []*graph.PlannedAction, strategies []buildexec.BatchStrategy) []waveUnit {
	batchable := make([]*graph.PlannedAction, 0, len(wave))
	var traced []*graph.PlannedAction
	for _, pa := range wave {
		if pa != nil && pa.Target != nil && pa.Target.TraceVFS {
			traced = append(traced, pa)
		} else {
			batchable = append(batchable, pa)
		}
	}
	remaining := batchable
	var units []waveUnit
	for _, st := range strategies {
		if st == nil || len(remaining) == 0 {
			continue
		}
		batches, rest := st.Group(remaining)
		for _, b := range batches {
			units = append(units, waveUnit{strategy: st, batch: b})
		}
		remaining = rest
	}
	remaining = append(remaining, traced...)
	for _, pa := range remaining {
		units = append(units, waveUnit{
			strategy: nil,
			batch: buildexec.Batch{
				Language:  pa.Target.Language,
				ModuleDir: pa.Target.ModuleDir,
				Kind:      pa.Target.Kind,
				Actions:   []*graph.PlannedAction{pa},
			},
		})
	}
	return units
}
