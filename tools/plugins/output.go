package plugins

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/catnaut/hypergravity/core/kernel"
)

// collapseCarriageReturns keeps only what a terminal would display on each line
// (the text after the last '\r'), eliminating progress-bar token waste.
func collapseCarriageReturns(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if !strings.ContainsRune(line, '\r') {
			continue
		}
		parts := strings.Split(line, "\r")
		keep := ""
		for j := len(parts) - 1; j >= 0; j-- {
			if parts[j] != "" {
				keep = parts[j]
				break
			}
		}
		lines[i] = keep
	}
	return strings.Join(lines, "\n")
}

func Output(inlineLimit, previewBytes int) kernel.Plugin {
	if inlineLimit <= 0 {
		inlineLimit = 40000
	}
	if previewBytes <= 0 {
		previewBytes = 8000
	}
	return kernel.PluginFunc{PluginName: "output", Fn: func(h *kernel.Hooks) {
		h.Use(kernel.OrderMiddle, func(c *kernel.CallContext, next kernel.Next) error {
			c.Req.MaxLogBytes = inlineLimit
			c.Req.PreviewBytes = previewBytes
			if err := next(c); err != nil {
				return err
			}
			s := collapseCarriageReturns(strings.ToValidUTF8(c.Res.Text, "\uFFFD"))
			truncated := len(s) > inlineLimit || (c.Res.RawBytes > int64(inlineLimit) && c.Res.RawBytes > int64(len(c.Res.Text)))
			if truncated {
				marker := "\n[truncated"
				if c.Res.RawBytes > 0 {
					marker += fmt.Sprintf(" %d bytes", c.Res.RawBytes)
				}
				if c.Res.LogPath != "" {
					marker += fmt.Sprintf(" log=%s — inspect with grep -n / sed -n", c.Res.LogPath)
				}
				marker += "]\n"
				// Keep 1/3 head and 2/3 tail (errors appear in tail ~66% of the time), snapping to line boundaries.
				budget := inlineLimit - len(marker)
				if budget < 12 {
					budget = inlineLimit
				}
				headBudget := min(previewBytes, max(1, budget/3))
				tailBudget := min(previewBytes*2, max(1, budget-headBudget))
				if headBudget+tailBudget > len(s) {
					headBudget = min(headBudget, len(s)/3)
					tailBudget = min(tailBudget, len(s)-headBudget)
				}
				left := headBudget
				if idx := strings.LastIndexByte(s[:left], '\n'); idx >= left/2 {
					left = idx + 1
				}
				right := len(s) - tailBudget
				if idx := strings.IndexByte(s[right:], '\n'); idx >= 0 && idx <= tailBudget/2 {
					right += idx + 1
				}
				for left > 0 && !utf8.RuneStart(s[left]) {
					left--
				}
				for right < len(s) && !utf8.RuneStart(s[right]) {
					right++
				}
				s = s[:left] + marker + s[right:]
			}
			c.Res.Text = s
			return nil
		})
	}}
}
