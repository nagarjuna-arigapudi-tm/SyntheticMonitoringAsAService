package deploy

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// A small YAML emitter for manifests (map[string]any / []any / scalars), so
// packages read like hand-written Kubernetes YAML without a YAML dependency.
// Strings that could be misread are written as JSON double-quoted scalars,
// which are valid YAML.

var keyOrder = map[string]int{"apiVersion": 0, "kind": 1, "metadata": 2, "name": 3, "namespace": 4, "labels": 5, "annotations": 6, "type": 7, "immutable": 8, "data": 9, "stringData": 10, "spec": 11}

var plainRe = regexp.MustCompile(`^[A-Za-z_./][A-Za-z0-9_./:=@+-]*$`)

func needsQuote(s string) bool {
	if s == "" || !plainRe.MatchString(s) || strings.HasSuffix(s, ":") || strings.Contains(s, ": ") {
		return true
	}
	switch strings.ToLower(s) {
	case "true", "false", "yes", "no", "on", "off", "null", "~", "y", "n":
		return true
	}
	return false
}

func scalar(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		if needsQuote(x) {
			b, _ := json.Marshal(x)
			return string(b)
		}
		return x
	case bool, int, int64, float64:
		b, _ := json.Marshal(x)
		return string(b)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		oa, aok := keyOrder[keys[a]]
		ob, bok := keyOrder[keys[b]]
		switch {
		case aok && bok:
			return oa < ob
		case aok:
			return true
		case bok:
			return false
		}
		return keys[a] < keys[b]
	})
	return keys
}

func emptyCollection(v any) (string, bool) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			return "{}", true
		}
	case []any:
		if len(x) == 0 {
			return "[]", true
		}
	case []string:
		if len(x) == 0 {
			return "[]", true
		}
	case map[string]string:
		if len(x) == 0 {
			return "{}", true
		}
	}
	return "", false
}

// normalize turns typed maps/slices into map[string]any / []any.
func normalize(v any) any {
	switch x := v.(type) {
	case map[string]string:
		m := make(map[string]any, len(x))
		for k, s := range x {
			m[k] = s
		}
		return m
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	case []map[string]any:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	}
	return v
}

func writeYAML(b *strings.Builder, v any, indent int) {
	pad := strings.Repeat("  ", indent)
	switch x := normalize(v).(type) {
	case map[string]any:
		for _, k := range sortedKeys(x) {
			val := normalize(x[k])
			key := k
			if needsQuote(k) {
				key = scalar(k)
			}
			if e, ok := emptyCollection(val); ok {
				fmt.Fprintf(b, "%s%s: %s\n", pad, key, e)
				continue
			}
			switch val.(type) {
			case map[string]any:
				fmt.Fprintf(b, "%s%s:\n", pad, key)
				writeYAML(b, val, indent+1)
			case []any:
				fmt.Fprintf(b, "%s%s:\n", pad, key)
				writeYAML(b, val, indent)
			default:
				fmt.Fprintf(b, "%s%s: %s\n", pad, key, scalar(val))
			}
		}
	case []any:
		for _, item := range x {
			item = normalize(item)
			if e, ok := emptyCollection(item); ok {
				fmt.Fprintf(b, "%s- %s\n", pad, e)
				continue
			}
			switch item.(type) {
			case map[string]any:
				var sub strings.Builder
				writeYAML(&sub, item, indent+1)
				s := sub.String()
				// "- " replaces the first line's indentation
				fmt.Fprintf(b, "%s- %s", pad, strings.TrimPrefix(s, strings.Repeat("  ", indent+1)))
			case []any:
				fmt.Fprintf(b, "%s-\n", pad)
				writeYAML(b, item, indent+1)
			default:
				fmt.Fprintf(b, "%s- %s\n", pad, scalar(item))
			}
		}
	default:
		fmt.Fprintf(b, "%s%s\n", pad, scalar(x))
	}
}

// ToYAML renders objects as a multi-document YAML stream.
func ToYAML(objs []Object) string {
	var b strings.Builder
	for i, o := range objs {
		if i > 0 {
			b.WriteString("---\n")
		}
		writeYAML(&b, o, 0)
	}
	return b.String()
}
