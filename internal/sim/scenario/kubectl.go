package scenario

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Kubectl runs a scenario's real-site steps: an argument list starting
// with "kubectl", against one kubeconfig context.
type Kubectl interface {
	Run(ctx context.Context, kubeContext string, args []string) error
}

// ExecKubectl runs the kubectl binary at Path (default "kubectl"), adding
// --context after the command name. Steps can't pick their own context or
// credentials (Real.validate).
type ExecKubectl struct {
	Path string
}

// Run implements Kubectl.
func (k ExecKubectl) Run(ctx context.Context, kubeContext string, args []string) error {
	if len(args) == 0 || args[0] != "kubectl" || kubeContext == "" {
		return fmt.Errorf("%w: a kubectl step and a context, got %q on %q", ErrInvalid, args, kubeContext)
	}
	path := k.Path
	if path == "" {
		path = "kubectl"
	}
	argv := append([]string{"--context", kubeContext}, args[1:]...)
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, path, argv...) //nolint:gosec // argument lists from the validated catalogue, no shell
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kubectl %s: %w: %s", strings.Join(argv, " "), err, bytes.TrimSpace(out.Bytes()))
	}
	return nil
}

// InjectReal runs s's real-site steps in order. If one fails, the steps
// already run are reverted.
func InjectReal(ctx context.Context, k Kubectl, s *Scenario, kubeContext string) error {
	if s.Real == nil {
		return fmt.Errorf("%w: %s has no real-site variant", ErrInvalid, s.ID)
	}
	for i, step := range s.Real.Steps {
		if err := k.Run(ctx, kubeContext, step.Run); err != nil {
			undo := revertSteps(ctx, k, s.Real.Steps[:i], kubeContext)
			return errors.Join(fmt.Errorf("injecting %s: %w", s.ID, err), undo)
		}
	}
	return nil
}

// RevertReal runs s's revert steps, last step first.
func RevertReal(ctx context.Context, k Kubectl, s *Scenario, kubeContext string) error {
	if s.Real == nil {
		return fmt.Errorf("%w: %s has no real-site variant", ErrInvalid, s.ID)
	}
	return revertSteps(ctx, k, s.Real.Steps, kubeContext)
}

func revertSteps(ctx context.Context, k Kubectl, steps []RealStep, kubeContext string) error {
	var errs []error
	for i := len(steps) - 1; i >= 0; i-- {
		if err := k.Run(ctx, kubeContext, steps[i].Revert); err != nil {
			errs = append(errs, fmt.Errorf("reverting: %w", err))
		}
	}
	return errors.Join(errs...)
}
