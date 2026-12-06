package scheduler

import (
	"fmt"
	"sort"
	"strings"

	"homescript-server/internal/history"
)

// condition is one attribute test of device.wait.
type condition struct {
	attr string
	op   string // eq, ne, gt, gte, lt, lte
	want interface{}
}

// parseConditions converts {attr = value} or {attr = {gt = 10, lt = 20}}.
func parseConditions(spec map[string]interface{}) ([]condition, error) {
	if len(spec) == 0 {
		return nil, fmt.Errorf("empty condition")
	}
	var out []condition
	for attr, v := range spec {
		ops, isMap := v.(map[string]interface{})
		if !isMap {
			out = append(out, condition{attr: attr, op: "eq", want: v})
			continue
		}
		if len(ops) == 0 {
			return nil, fmt.Errorf("%s: empty operator table", attr)
		}
		for op, want := range ops {
			switch op {
			case "eq", "ne":
			case "gt", "gte", "lt", "lte":
				if _, ok := history.Numeric(want); !ok {
					return nil, fmt.Errorf("%s.%s: number expected, got %v", attr, op, want)
				}
			default:
				return nil, fmt.Errorf("%s: unknown operator %q (eq, ne, gt, gte, lt, lte)", attr, op)
			}
			out = append(out, condition{attr: attr, op: op, want: want})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].attr+out[i].op < out[j].attr+out[j].op })
	return out, nil
}

// matchAll reports whether state satisfies every condition.
func matchAll(conds []condition, state map[string]interface{}) bool {
	for _, c := range conds {
		v, ok := state[c.attr]
		if !ok || !c.match(v) {
			return false
		}
	}
	return true
}

func (c condition) match(v interface{}) bool {
	switch c.op {
	case "eq":
		return looseEqual(v, c.want)
	case "ne":
		return !looseEqual(v, c.want)
	}
	a, ok1 := history.Numeric(v)
	b, ok2 := history.Numeric(c.want)
	if !ok1 || !ok2 {
		return false
	}
	switch c.op {
	case "gt":
		return a > b
	case "gte":
		return a >= b
	case "lt":
		return a < b
	case "lte":
		return a <= b
	}
	return false
}

// looseEqual compares numbers numerically and everything else as
// case-insensitive text ("ON" == "on", true == "true").
func looseEqual(a, b interface{}) bool {
	if _, isStr := a.(string); !isStr {
		if x, ok := history.Numeric(a); ok {
			if y, ok := history.Numeric(b); ok {
				return x == y
			}
		}
	}
	return strings.EqualFold(fmt.Sprint(a), fmt.Sprint(b))
}
