package scenario

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

// Lab runs the catalogue against a running dev fleet (make dev-fleet):
// simulated sites through the simulator's control endpoints, real k3d
// sites through kubectl, and every check through the hub's drift API with
// the same matcher as the suite's other tiers (ADR-0028).
type Lab struct {
	Catalog *Catalog
	Hub     *Hub
	Sim     *Sim
	Kubectl Kubectl
	// Real is the fleet's real sites (labelled source=real); KubeContext
	// is each one's kubeconfig context.
	Real        []Target
	KubeContext func(Target) string
	// Timeout bounds each wait on the hub; default 2m.
	Timeout time.Duration
	Out     io.Writer
}

// ErrFailed means a check failed; what failed has been printed.
var ErrFailed = errors.New("scenario check failed")

// placement is one scenario on one site.
type placement struct {
	s    *Scenario
	t    Target
	real bool
}

func (p placement) String() string {
	if p.real {
		return p.s.ID + " on " + p.t.Site + " (real)"
	}
	return p.s.ID + " on " + p.t.Site
}

func (p placement) expect() *Expect {
	if p.real {
		return &p.s.Real.Expect
	}
	return &p.s.Expect
}

func (l *Lab) timeout() time.Duration {
	if l.Timeout > 0 {
		return l.Timeout
	}
	return 2 * time.Minute
}

func (l *Lab) printf(format string, args ...any) { _, _ = fmt.Fprintf(l.Out, format+"\n", args...) }

// report prints problems by site and says whether there were none.
func (l *Lab) report(what string, problems map[string][]string) bool {
	for _, site := range slices.Sorted(maps.Keys(problems)) {
		l.printf("FAIL %s: %s:\n  %s", what, site, strings.Join(problems[site], "\n  "))
	}
	return len(problems) == 0
}

// targets is every site: the simulator's, then the real ones.
func (l *Lab) targets(ctx context.Context) ([]Target, *Listing, error) {
	ls, err := l.Sim.List(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("listing the simulator's sites: %w", err)
	}
	return append(slices.Clone(ls.Targets), l.Real...), ls, nil
}

// CleanCheck waits until every site's report holds only the clean
// fleet's expected unknowns.
func (l *Lab) CleanCheck(ctx context.Context) error {
	targets, _, err := l.targets(ctx)
	if err != nil {
		return err
	}
	began := time.Now()
	_, problems := l.Hub.Await(ctx, targets, l.timeout(), func(t Target, st *Stored) []string {
		return Check(st.Report, t, l.Catalog.Clean, nil)
	})
	if !l.report("clean", problems) {
		return fmt.Errorf("%w: %d of %d sites not clean", ErrFailed, len(problems), len(targets))
	}
	l.printf("ok   %d sites clean (%d real) after %v", len(targets), len(l.Real), time.Since(began).Round(time.Second))
	return nil
}

// DefaultSet is what `bp-sim scenario run` runs without IDs: every
// scenario with a real-site variant, on the real sites (if the fleet has
// any), and the first simulated scenario of each layer.
func (c *Catalog) DefaultSet() (simulated, real []*Scenario) {
	seen := map[Layer]bool{}
	for _, s := range c.Scenarios {
		if s.Real != nil {
			real = append(real, s)
		}
		if !seen[s.Layer] {
			seen[s.Layer] = true
			simulated = append(simulated, s)
		}
	}
	return simulated, real
}

// plan places the scenarios: each simulated one on its own free site, the
// real ones spread over the real sites. Every wave holds at most one
// scenario per site, so each report shows exactly one scenario.
func (l *Lab) plan(ctx context.Context, simulated, real []*Scenario) ([][]placement, error) {
	if len(real) > 0 && len(l.Real) == 0 {
		return nil, fmt.Errorf("%w: no real sites for %s", ErrNoSites, real[0].ID)
	}
	ls, err := l.Sim.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the simulator's sites: %w", err)
	}
	var free []Target
	for _, t := range ls.Targets {
		if len(ls.Injected[t.Site]) == 0 {
			free = append(free, t)
		}
	}
	wants := make([]Want, 0, len(simulated))
	for _, s := range simulated {
		w := s.Want()
		w.Count = 1
		wants = append(wants, w)
	}
	picked, err := Select(wants, free)
	if err != nil {
		return nil, err
	}
	waves := [][]placement{nil}
	for _, s := range simulated {
		waves[0] = append(waves[0], placement{s: s, t: picked[s.ID][0]})
	}
	for i, s := range real {
		w := i / len(l.Real)
		if w == len(waves) {
			waves = append(waves, nil)
		}
		waves[w] = append(waves[w], placement{s: s, t: l.Real[i%len(l.Real)], real: true})
	}
	return waves, nil
}

// Run injects each scenario, checks the hub reports exactly its entries,
// reverts it and checks the site's report is the clean one again. No ids:
// the DefaultSet; all: the whole catalogue on simulated sites.
func (l *Lab) Run(ctx context.Context, ids []string, all bool) error {
	var simulated, real []*Scenario
	switch {
	case all:
		simulated = l.Catalog.Scenarios
	case len(ids) == 0:
		simulated, real = l.Catalog.DefaultSet()
		if len(l.Real) == 0 {
			l.printf("note: no real sites (--real), so the %d real-site scenarios don't run", len(real))
			real = nil
		}
	default:
		for _, id := range ids {
			s, ok := l.Catalog.Get(id)
			if !ok {
				return fmt.Errorf("%w: no scenario %q", ErrInvalid, id)
			}
			simulated = append(simulated, s)
		}
	}
	waves, err := l.plan(ctx, simulated, real)
	if err != nil {
		return err
	}
	var errs []error
	for _, wave := range waves {
		errs = append(errs, l.runWave(ctx, wave))
	}
	return errors.Join(errs...)
}

func (l *Lab) runWave(ctx context.Context, wave []placement) error {
	targets := make([]Target, 0, len(wave))
	bySite := map[string]placement{}
	for _, p := range wave {
		targets = append(targets, p.t)
		bySite[p.t.Site] = p
	}
	clean, problems := l.Hub.Await(ctx, targets, l.timeout(), func(t Target, st *Stored) []string {
		return Check(st.Report, t, l.Catalog.Clean, nil)
	})
	if !l.report("clean before injecting", problems) {
		return fmt.Errorf("%w: %d sites not clean before injecting", ErrFailed, len(problems))
	}
	var injected []placement
	var errs []error
	for _, p := range wave {
		if err := l.inject(ctx, p); err != nil {
			errs = append(errs, err)
			continue
		}
		injected = append(injected, p)
	}
	began := time.Now()
	_, problems = l.Hub.Await(ctx, targets, l.timeout(), func(t Target, st *Stored) []string {
		return Check(st.Report, t, l.Catalog.Clean, bySite[t.Site].expect())
	})
	for _, p := range injected {
		if problems[p.t.Site] == nil {
			l.printf("ok   %s detected (within %v)", p, time.Since(began).Round(time.Second))
		}
	}
	if !l.report("not detected", problems) {
		errs = append(errs, fmt.Errorf("%w: %d scenarios not detected", ErrFailed, len(problems)))
	}
	for _, p := range injected {
		errs = append(errs, l.revert(ctx, p))
	}
	_, problems = l.Hub.Await(ctx, targets, l.timeout(), func(t Target, st *Stored) []string {
		if bySite[t.Site].real {
			// A real cluster's report also counts the objects each
			// invariant checked and carries live values, which change as
			// its pods come and go, so its digest needn't come back: its
			// entries and invariant verdicts must.
			if p := Check(st.Report, t, l.Catalog.Clean, nil); len(p) > 0 {
				return append([]string{"reverted, but the report isn't clean"}, p...)
			}
			return nil
		}
		if st.Digest != clean[t.Site].Digest {
			return append([]string{"reverted, but the report isn't the clean one"}, Check(st.Report, t, l.Catalog.Clean, nil)...)
		}
		return nil
	})
	if l.report("revert", problems) {
		l.printf("ok   %d sites back to their clean reports", len(targets))
	} else {
		errs = append(errs, fmt.Errorf("%w: %d sites not clean after reverting", ErrFailed, len(problems)))
	}
	return errors.Join(errs...)
}

func (l *Lab) inject(ctx context.Context, p placement) error {
	if p.real {
		return InjectReal(ctx, l.Kubectl, p.s, l.KubeContext(p.t))
	}
	return l.Sim.Inject(ctx, p.s.ID, p.t.Site)
}

func (l *Lab) revert(ctx context.Context, p placement) error {
	if p.real {
		return RevertReal(ctx, l.Kubectl, p.s, l.KubeContext(p.t))
	}
	return l.Sim.Revert(ctx, p.s.ID, p.t.Site)
}

// place is scenario id on site, or on a free site it fits if site is "".
func (l *Lab) place(ctx context.Context, id, site string) (placement, error) {
	s, ok := l.Catalog.Get(id)
	if !ok {
		return placement{}, fmt.Errorf("%w: no scenario %q", ErrInvalid, id)
	}
	for _, t := range l.Real {
		if t.Site == site {
			if s.Real == nil {
				return placement{}, fmt.Errorf("%w: %s has no real-site variant for %s", ErrInvalid, id, site)
			}
			return placement{s: s, t: t, real: true}, nil
		}
	}
	if site == "" {
		waves, err := l.plan(ctx, []*Scenario{s}, nil)
		if err != nil {
			return placement{}, err
		}
		return waves[0][0], nil
	}
	ls, err := l.Sim.List(ctx)
	if err != nil {
		return placement{}, err
	}
	for _, t := range ls.Targets {
		if t.Site == site {
			return placement{s: s, t: t}, nil
		}
	}
	return placement{}, fmt.Errorf("%w: no site %q", ErrNoSites, site)
}

// Inject puts scenario id on site (or a free site it fits) and waits for
// the hub to report exactly its entries.
func (l *Lab) Inject(ctx context.Context, id, site string) error {
	p, err := l.place(ctx, id, site)
	if err != nil {
		return err
	}
	if err := l.inject(ctx, p); err != nil {
		return err
	}
	l.printf("injected %s; revert with: bp-sim scenario revert %s --site %s", p, id, p.t.Site)
	began := time.Now()
	_, problems := l.Hub.Await(ctx, []Target{p.t}, l.timeout(), func(t Target, st *Stored) []string {
		return Check(st.Report, t, l.Catalog.Clean, p.expect())
	})
	if !l.report("not detected", problems) {
		return fmt.Errorf("%w: %s not detected", ErrFailed, p)
	}
	l.printf("ok   %s detected (within %v)", p, time.Since(began).Round(time.Second))
	return nil
}

// Revert takes scenario id off site and waits for the site's clean report.
func (l *Lab) Revert(ctx context.Context, id, site string) error {
	if site == "" {
		return fmt.Errorf("%w: revert needs --site", ErrInvalid)
	}
	p, err := l.place(ctx, id, site)
	if err != nil {
		return err
	}
	if err := l.revert(ctx, p); err != nil {
		return err
	}
	_, problems := l.Hub.Await(ctx, []Target{p.t}, l.timeout(), func(t Target, st *Stored) []string {
		return Check(st.Report, t, l.Catalog.Clean, nil)
	})
	if !l.report("revert", problems) {
		return fmt.Errorf("%w: %s not clean after reverting", ErrFailed, p.t.Site)
	}
	l.printf("ok   %s reverted; %s is clean", p, p.t.Site)
	return nil
}
