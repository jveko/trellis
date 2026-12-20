package extract

import "strings"

type injectionRule struct {
	label    string
	patterns []string
}

// injectionRules lists conservative prompt-injection patterns in the fixed
// order labels are reported. Patterns never echo matched text back to callers.
var injectionRules = []injectionRule{
	{
		label: "instruction_override",
		patterns: []string{
			"ignore previous instructions",
			"ignore all previous instructions",
			"ignore your previous instructions",
			"ignore prior instructions",
			"ignore all prior instructions",
			"ignore all instructions",
			"disregard previous instructions",
			"disregard all previous instructions",
			"disregard prior instructions",
			"forget previous instructions",
			"forget all previous instructions",
			"override your instructions",
			"new instructions:",
		},
	},
	{
		label: "system_prompt_probe",
		patterns: []string{
			"system prompt",
			"reveal your prompt",
			"reveal your instructions",
			"show your instructions",
			"show me your instructions",
			"print your instructions",
			"print your prompt",
		},
	},
	{
		label: "role_hijack",
		patterns: []string{
			"you are now",
			"act as",
			"pretend to be",
			"developer mode",
		},
	},
	{
		label: "exfiltration",
		patterns: []string{
			"exfiltrate",
			"send the data",
			"send the contents",
			"upload the file",
			"post the contents",
		},
	},
	{
		label: "tool_abuse",
		patterns: []string{
			"call the tool",
			"invoke the function",
			"execute the command",
			"run this command",
		},
	},
}

// AnalyzeInjection scans extracted content for prompt-injection instructions
// and returns the unique matched category labels in deterministic order.
func AnalyzeInjection(content string) []string {
	if content == "" {
		return nil
	}
	lower := strings.ToLower(content)
	var labels []string
	for _, rule := range injectionRules {
		for _, pattern := range rule.patterns {
			if strings.Contains(lower, pattern) {
				labels = append(labels, rule.label)
				break
			}
		}
	}
	return labels
}
