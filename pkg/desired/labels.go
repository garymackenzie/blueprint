package desired

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Policy labels carried on scopes (PLAN §3.4, ADR-0020). Enforcement is
// P4; here they are validated data.
const (
	LabelApproval          = "blueprint.io/approval"
	LabelMaintenanceWindow = "blueprint.io/maintenance-window"
	// LabelPrefix is reserved: only the labels above may use it.
	LabelPrefix = "blueprint.io/"
)

// ApprovalLevels are the values of LabelApproval (PLAN §3.4).
var ApprovalLevels = []string{"always", "usually", "rarely", "never"}

// The same label key rule as the hub's site labels.
var labelKeyRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._/-]{0,61}[a-zA-Z0-9])?$`)

// checkLabel is the problem with one label, or "".
func checkLabel(k, v string) string {
	if !labelKeyRE.MatchString(k) {
		return "label keys are 1-63 letters, digits and ._/-"
	}
	if len(v) > 256 {
		return "label values are at most 256 characters"
	}
	switch {
	case k == LabelApproval:
		if !slices.Contains(ApprovalLevels, v) {
			return fmt.Sprintf("want one of %s", strings.Join(ApprovalLevels, ", "))
		}
	case k == LabelMaintenanceWindow:
		if _, err := ParseWindows(v); err != nil {
			return err.Error()
		}
	case strings.HasPrefix(k, LabelPrefix):
		return fmt.Sprintf("unknown label; %s* is reserved for %s and %s", LabelPrefix, LabelApproval, LabelMaintenanceWindow)
	}
	return ""
}

// Window is one weekly maintenance window, in a time zone. End before
// Start means it runs past midnight.
type Window struct {
	Days       [7]bool // indexed by time.Weekday
	Start, End int     // minutes after midnight
	Zone       string  // IANA name; whether the zone exists is checked by the hub
}

// ErrWindow means a maintenance window is malformed.
var ErrWindow = errors.New("maintenance window")

var (
	windowRE = regexp.MustCompile(`^(\S+) (\d\d):(\d\d)-(\d\d):(\d\d) ([A-Za-z][A-Za-z0-9_+-]*(?:/[A-Za-z0-9_+-]+)*)$`)
	weekdays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
)

// ParseWindows parses LabelMaintenanceWindow values such as
// "sat,sun 01:00-05:00 Europe/Berlin" or "mon-fri 22:00-02:00 UTC",
// several separated by ";".
func ParseWindows(s string) ([]Window, error) {
	var out []Window
	for part := range strings.SplitSeq(s, ";") {
		part = strings.TrimSpace(part)
		m := windowRE.FindStringSubmatch(part)
		if m == nil {
			return nil, fmt.Errorf(`%w %q: want "DAYS HH:MM-HH:MM ZONE", e.g. "sat,sun 01:00-05:00 Europe/Berlin"`, ErrWindow, part)
		}
		w := Window{Zone: m[6]}
		var err error
		if w.Start, err = clock(m[2], m[3]); err == nil {
			w.End, err = clock(m[4], m[5])
		}
		if err == nil && w.Start == w.End {
			err = errors.New("starts when it ends")
		}
		if err == nil {
			err = days(&w, m[1])
		}
		if err != nil {
			return nil, fmt.Errorf("%w %q: %w", ErrWindow, part, err)
		}
		out = append(out, w)
	}
	return out, nil
}

func clock(h, m string) (int, error) {
	hh, _ := strconv.Atoi(h)
	mm, _ := strconv.Atoi(m)
	if hh > 23 || mm > 59 {
		return 0, fmt.Errorf("no time %s:%s", h, m)
	}
	return hh*60 + mm, nil
}

// days sets w.Days from "mon,wed-fri" (a range may wrap: "fri-mon").
func days(w *Window, spec string) error {
	for item := range strings.SplitSeq(spec, ",") {
		from, to, isRange := strings.Cut(item, "-")
		a, b := slices.Index(weekdays, from), slices.Index(weekdays, to)
		if !isRange {
			b = a
		}
		if a < 0 || b < 0 {
			return fmt.Errorf("unknown day in %q; use %s", item, strings.Join(weekdays, ","))
		}
		for d := a; ; d = (d + 1) % 7 {
			w.Days[d] = true
			if d == b {
				break
			}
		}
	}
	return nil
}

// Matches reports whether site labels satisfy the selector: every
// matchLabels entry and every expression (Kubernetes semantics: NotIn
// also matches when the key is absent).
func (s *Selector) Matches(labels map[string]string) bool {
	for k, v := range s.MatchLabels {
		if got, ok := labels[k]; !ok || got != v {
			return false
		}
	}
	for _, r := range s.MatchExpressions {
		v, ok := labels[r.Key]
		var match bool
		switch r.Operator {
		case OpIn:
			match = ok && slices.Contains(r.Values, v)
		case OpNotIn:
			match = !ok || !slices.Contains(r.Values, v)
		case OpExists:
			match = ok
		case OpDoesNotExist:
			match = !ok
		}
		if !match {
			return false
		}
	}
	return true
}
