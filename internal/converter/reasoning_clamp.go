package converter

import "strings"

// reasoningEffortRank 定义思考强度档位的单调序，用于「只降不升」裁剪。
var reasoningEffortRank = map[string]int{
	"none":    0,
	"minimal": 1,
	"low":     2,
	"medium":  3,
	"high":    4,
	"xhigh":   5,
	"max":     6,
}

// OverrideReasoningEffort 在上游请求体中写入指定档位。嵌套对象可能来自原始请求或配置，
// 只复制要修改的层，保留同级字段，避免影响后续候选或并发请求。
func OverrideReasoningEffort(body map[string]any, providerFormat, targetModel, effort string) {
	if _, known := reasoningEffortRank[effort]; !known || body == nil {
		return
	}
	copyObject := func(value any) map[string]any {
		obj, _ := value.(map[string]any)
		return shallowCopyMap(obj)
	}
	switch providerFormat {
	case "openai":
		body["reasoning_effort"] = effort
	case "openai-responses":
		reasoning := copyObject(body["reasoning"])
		reasoning["effort"] = effort
		body["reasoning"] = reasoning
	case "anthropic":
		output := copyObject(body["output_config"])
		if effort == "none" {
			body["thinking"] = map[string]any{"type": "disabled"}
			delete(output, "effort")
			if len(output) == 0 {
				delete(body, "output_config")
				return
			}
		} else {
			if effort == "minimal" {
				effort = "low"
			} else if effort == "xhigh" {
				effort = "max"
			}
			thinking := copyObject(body["thinking"])
			delete(thinking, "budget_tokens")
			thinking["type"] = "adaptive"
			body["thinking"] = thinking
			output["effort"] = effort
		}
		body["output_config"] = output
	case "gemini":
		generation := copyObject(body["generationConfig"])
		thinking := copyObject(generation["thinkingConfig"])
		if effort == "none" {
			delete(thinking, "thinkingLevel")
			delete(thinking, "includeThoughts")
			thinking["thinkingBudget"] = 0
		} else {
			delete(thinking, "thinkingBudget")
			thinking["thinkingLevel"] = geminiThinkingLevel(effort, targetModel)
			if _, exists := thinking["includeThoughts"]; !exists {
				thinking["includeThoughts"] = true
			}
		}
		generation["thinkingConfig"] = thinking
		body["generationConfig"] = generation
	}
}

// ClampReasoningEffort 按 providerFormat 将上游请求体中的思考强度向下裁剪到 maxEffort。
//
// 仅当请求中已有可识别档位且严格高于上限时才改写；未携带、已不超过上限、或遇到无法识别的
// 自定义值均保持原样。修改嵌套 map 前先浅拷贝，避免透传路径污染共享的 rawBody 影响后续候选。
func ClampReasoningEffort(body map[string]any, providerFormat, maxEffort string) {
	if body == nil {
		return
	}
	normalizedMax := strings.ToLower(strings.TrimSpace(maxEffort))
	maxRank, ok := clampableMaxEffortRank(normalizedMax)
	if !ok {
		return
	}

	switch providerFormat {
	case "openai":
		if next, changed := clampedEffortValue(body["reasoning_effort"], normalizedMax, maxRank, false); changed {
			body["reasoning_effort"] = next
		}
	case "openai-responses":
		reasoning, ok := body["reasoning"].(map[string]any)
		if !ok {
			return
		}
		if next, changed := clampedEffortValue(reasoning["effort"], normalizedMax, maxRank, false); changed {
			cloned := shallowCopyMap(reasoning)
			cloned["effort"] = next
			body["reasoning"] = cloned
		}
	case "gemini":
		genCfg, ok := body["generationConfig"].(map[string]any)
		if !ok {
			return
		}
		thinkingCfg, ok := genCfg["thinkingConfig"].(map[string]any)
		if !ok {
			return
		}
		// Gemini REST 无 minimal 档位，上限配 minimal 时落为最低可用档 low。
		if next, changed := clampedEffortValue(thinkingCfg["thinkingLevel"], normalizedMax, maxRank, true); changed {
			clonedThinking := shallowCopyMap(thinkingCfg)
			clonedThinking["thinkingLevel"] = next
			clonedGen := shallowCopyMap(genCfg)
			clonedGen["thinkingConfig"] = clonedThinking
			body["generationConfig"] = clonedGen
		}
	case "anthropic":
		outputCfg, ok := body["output_config"].(map[string]any)
		if !ok {
			return
		}
		// Anthropic output_config.effort 无 minimal 档位，上限配 minimal 时落为 low。
		if next, changed := clampedEffortValue(outputCfg["effort"], normalizedMax, maxRank, true); changed {
			cloned := shallowCopyMap(outputCfg)
			cloned["effort"] = next
			body["output_config"] = cloned
		}
	}
}

func clampableMaxEffortRank(maxEffort string) (int, bool) {
	switch maxEffort {
	case "minimal", "low", "medium", "high", "xhigh":
		return reasoningEffortRank[maxEffort], true
	default:
		return 0, false
	}
}

func clampedEffortValue(raw any, maxEffort string, maxRank int, floorMinimalToLow bool) (string, bool) {
	cur, ok := raw.(string)
	if !ok {
		return "", false
	}
	normalizedCur := strings.ToLower(strings.TrimSpace(cur))
	curRank, known := reasoningEffortRank[normalizedCur]
	if !known || curRank <= maxRank {
		return "", false
	}
	target := maxEffort
	if floorMinimalToLow && target == "minimal" {
		target = "low"
		// 若当前已是 low 且目标落地值也是 low，不再做无意义拷贝。
		if normalizedCur == "low" {
			return "", false
		}
	}
	return target, true
}
