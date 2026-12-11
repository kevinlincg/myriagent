package agent

import (
	"fmt"
	"github.com/kevinlincg/myriagent/internal/sysstat"
	"sort"
)

// 持有 h.mu，只發佈各 provider 的工作數，不外洩對話標題、目錄或提示詞。
func (h *Hub) hardwareWorkLocked(base *sysstat.Hardware) *sysstat.Hardware {
	out := sysstat.Hardware{}
	if base != nil {
		out = *base
	}
	counts := map[string]int{}
	for _, c := range h.convs {
		if c.running {
			name := sysstat.Clean(c.Meta.Provider, 40)
			if name != "" {
				counts[name]++
			}
		}
	}
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)
	out.ActiveAgents = []string{}
	for _, name := range names {
		if len(out.ActiveAgents) == 5 {
			break
		}
		out.ActiveAgents = append(out.ActiveAgents, fmt.Sprintf("%s · %d 個工作", name, counts[name]))
	}
	return &out
}
