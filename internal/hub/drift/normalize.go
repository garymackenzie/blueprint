package drift

import (
	"encoding/json"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// The built-in normalisation (ADR-0026). Only fields desired state writes
// are compared (ADR-0020 §8), so status, managed fields, UIDs and
// timestamps never are. What's left are values that legitimately differ
// inside compared fields. Each entry here is tested; adding one needs a
// code review, like adding an invariant rule.

// ignoreRule is a field that is never compared, and why.
type ignoreRule struct {
	path   desired.Path
	reason string
}

// builtinIgnore lists fields controllers rewrite: never compared, even
// when desired state sets them.
var builtinIgnore = []ignoreRule{
	{desired.Path{"metadata", "annotations", "deployment.kubernetes.io/revision"}, "the Deployment controller bumps it on every rollout"},
	{desired.Path{"metadata", "annotations", "kubectl.kubernetes.io/last-applied-configuration"}, "kubectl writes it on apply (and the agent drops it)"},
	{desired.Path{"spec", "template", "metadata", "annotations", "kubectl.kubernetes.io/restartedAt"}, "kubectl rollout restart writes it"},
}

// ignored reports whether an expected field at path p isn't compared: the
// item's own ignore paths (already dropped at render time; applied again
// as a safety net) or the built-in table.
func ignored(p desired.Path, itemIgnore []desired.Path) bool {
	return slices.ContainsFunc(itemIgnore, p.HasPrefix) ||
		slices.ContainsFunc(builtinIgnore, func(r ignoreRule) bool { return p.HasPrefix(r.path) })
}

// quantityField reports whether the field at p of an object of key k
// holds Kubernetes quantities: container resources (and anything else
// under "resources"), and a Longhorn volume's size.
func quantityField(k render.Key, p desired.Path) bool {
	if slices.Contains(p, "resources") {
		return true
	}
	return k.Group == "longhorn.io" && k.Kind == "Volume" && slices.Equal(p, desired.Path{"spec", "size"})
}

// quantitySuffixes are Kubernetes quantity suffixes and their factors.
var quantitySuffixes = []struct {
	suffix string
	factor *big.Rat
}{
	// Two-letter binary suffixes first, so "Mi" isn't read as "M".
	{"Ki", pow(2, 10)},
	{"Mi", pow(2, 20)},
	{"Gi", pow(2, 30)},
	{"Ti", pow(2, 40)},
	{"Pi", pow(2, 50)},
	{"Ei", pow(2, 60)},
	{"n", new(big.Rat).SetFrac64(1, 1_000_000_000)},
	{"u", new(big.Rat).SetFrac64(1, 1_000_000)},
	{"m", new(big.Rat).SetFrac64(1, 1000)},
	{"k", pow(10, 3)},
	{"M", pow(10, 6)},
	{"G", pow(10, 9)},
	{"T", pow(10, 12)},
	{"P", pow(10, 15)},
	{"E", pow(10, 18)},
}

func pow(base, exp int64) *big.Rat {
	return new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(base), big.NewInt(exp), nil))
}

// maxQuantityLen bounds what is parsed: hostile input can't make big.Rat
// allocate without bound (an exponent like 1e999999999).
const maxQuantityLen = 64

// parseQuantity parses a Kubernetes quantity ("500m", "1Gi", "0.5", "2e3")
// or a JSON number as an exact value.
func parseQuantity(v any) (*big.Rat, bool) {
	var s string
	switch t := v.(type) {
	case string:
		s = t
	case json.Number:
		s = t.String()
	default:
		return nil, false
	}
	if s == "" || len(s) > maxQuantityLen {
		return nil, false
	}
	factor := big.NewRat(1, 1)
	for _, q := range quantitySuffixes {
		if num, ok := strings.CutSuffix(s, q.suffix); ok {
			s, factor = num, q.factor
			break
		}
	}
	mant, exp, hasExp := strings.Cut(strings.ToLower(s), "e")
	if !decimal(mant) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(mant)
	if !ok {
		return nil, false
	}
	if hasExp {
		digits := strings.TrimLeft(exp, "+-")
		// |exponent| < 1000 is plenty for any quantity, and bounds the work.
		if len(exp)-len(digits) > 1 || digits == "" || len(digits) > 3 || strings.Trim(digits, "0123456789") != "" {
			return nil, false
		}
		e, _ := strconv.Atoi(digits)
		ten := pow(10, int64(e))
		if exp[0] == '-' {
			ten.Inv(ten)
		}
		r.Mul(r, ten)
	}
	return r.Mul(r, factor), true
}

// decimal reports whether s is a plain decimal number: an optional sign,
// digits and at most one point, with at least one digit.
func decimal(s string) bool {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "-"), "+")
	whole, frac, _ := strings.Cut(s, ".")
	allDigits := func(t string) bool { return strings.Trim(t, "0123456789") == "" }
	return whole+frac != "" && allDigits(whole) && allDigits(frac)
}
