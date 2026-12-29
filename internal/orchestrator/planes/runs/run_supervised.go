package runs

import (
	"context"
	"fmt"
)

func (p PlanePanic) Error() string {
	if p.Rebuild {
		return fmt.Sprintf("run plane %s panicked holding its state lock: %v", p.Where, p.Value)
	}
	return fmt.Sprintf("run plane %s panicked: %v", p.Where, p.Value)
}

func (r *RunConnector) Supervised(fail func(error) bool) (start func() error) {
	r.OnPanic(func(panicked PlanePanic) {
		if panicked.Rebuild && !fail(panicked) {
			r.scheduleRebuild()
		}
	})
	return r.supervisedStart
}

func (r *RunConnector) supervisedStart() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*runStopWait)
	defer cancel()
	if r.NeedsRebuild() {
		return r.Rebuild(ctx)
	}
	return r.Resume(ctx)
}

func (a *ActionConnector) RunConnector() *RunConnector { return a.run }
