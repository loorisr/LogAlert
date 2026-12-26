package config

import (
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const labelPrefix = "loggifly."

// parseLabels converts loggifly.* labels to the same tree as the YAML file:
//
//	loggifly.keywords=a,b           loggifly.keywords.0.regex=...
//	loggifly.container_events=die   loggifly.keywords.0.buffer.seconds=5
//	loggifly.buffer.seconds=5       loggifly.<setting>=...
func parseLabels(labels map[string]string) map[string]any {
	out := map[string]any{}
	keys := sortedKeys(labels)
	// Short keys first, so that keywords.0 comes before keywords.0.regex.
	sort.SliceStable(keys, func(i, j int) bool { return len(keys[i]) < len(keys[j]) })

	indexed := map[string]map[int]map[string]any{"keywords": {}, "container_events": {}}
	simple := map[string][]any{}
	for _, key := range keys {
		rest, ok := strings.CutPrefix(key, labelPrefix)
		if !ok || rest == "" {
			continue
		}
		value, parts := labels[key], strings.Split(rest, ".")
		field := parts[0]
		items, isList := indexed[field]
		ignore := func() { slog.Warn("ignoring unsupported label", "label", key) }

		switch {
		case len(parts) == 1 && isList:
			simple[field] = splitList(value)
		case len(parts) == 1 && field == "ignore_keywords":
			out[field] = splitList(value)
		case len(parts) == 1:
			out[field] = value
		case field == "buffer" && len(parts) == 2:
			section(out, "buffer")[parts[1]] = value
		case isList:
			i, err := strconv.Atoi(parts[1])
			if err != nil || i < 0 {
				ignore()
				continue
			}
			item := items[i]
			if item == nil {
				item = map[string]any{}
				items[i] = item
			}
			switch {
			case len(parts) == 2 && field == "keywords":
				item["keyword"] = value
			case len(parts) == 2:
				item["event"] = value
			case len(parts) == 3 && (parts[2] == "all_of" || parts[2] == "ignore_keywords"):
				item[parts[2]] = splitList(value)
			case len(parts) == 3:
				item[parts[2]] = value
			case len(parts) == 4 && (parts[2] == "buffer" || parts[2] == "trigger_on"):
				section(item, parts[2])[parts[3]] = value
			default:
				ignore()
			}
		default:
			ignore()
		}
	}
	for field, items := range indexed {
		order := make([]int, 0, len(items))
		for i := range items {
			order = append(order, i)
		}
		slices.Sort(order)
		var list []any
		for _, i := range order {
			list = append(list, items[i])
		}
		if list = append(list, simple[field]...); list != nil {
			out[field] = list
		}
	}
	return out
}

// decodeLabels returns nil when the labels are invalid.
func decodeLabels(name string, labels map[string]string, swarm bool) *Rule {
	tree := parseLabels(labels)
	delete(tree, "monitor")
	delete(tree, "ignore_config")
	d := &decoder{strict: Strict()}
	o := d.object("labels", tree)
	r := &Rule{
		Keywords: o.keywords("keywords", swarm),
		Events:   o.events("container_events", swarm),
		Settings: o.settings(),
	}
	for _, k := range sortedKeys(o.m) {
		if !o.seen[k] {
			slog.Warn("ignoring unknown label", "container", name, "label", labelPrefix+k)
		}
	}
	if len(d.errs) > 0 {
		slog.Error("invalid labels", "container", name, "errors", strings.Join(d.errs, "; "))
		return nil
	}
	return r
}
