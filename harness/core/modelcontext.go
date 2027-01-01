// SPDX-License-Identifier: Apache-2.0

package core

func (h transcript) modelItems(model string) []Item {
	var items []Item
	for _, s := range h.Steps {
		items = appendInputs(items, s.Inputs)
		if s.Summary != "" {
			items = append(items, Item{Role: "assistant", Text: "Summary of the earlier conversation:\n" + s.Summary})
		}
		if model == s.Model {
			items = append(items, s.Output...)
		} else {
			for _, item := range s.Output {
				if item.Call != nil {
					items = append(items, Item{Call: item.Call})
				} else if item.visibleText() {
					items = append(items, Item{Role: "assistant", Text: item.Text})
				}
			}
		}
		for _, r := range s.Results {
			text := "Tool result unknown after interruption. The action may already have taken effect. Check the current state before retrying."
			if r.Output != nil {
				text = *r.Output
			}
			items = append(items, Item{Result: &ToolResult{CallID: r.CallID, Output: text, IsError: r.IsError}})
		}
	}
	return appendInputs(items, h.Pending)
}

func (item Item) visibleText() bool {
	return item.Role == "assistant" && !item.Reasoning && item.Call == nil && item.Text != ""
}

func appendInputs(items []Item, inputs []Message) []Item {
	for _, in := range inputs {
		items = append(items, Item{Role: in.Role, Text: in.Text, Images: in.Images})
	}
	return items
}
