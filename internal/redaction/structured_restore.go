package redaction

import (
	"encoding/json"
	"fmt"
	"strings"
)

// 同时限制未闭合的结构化流增量与单个还原后的 JSON 文本，避免多选项或
// 重复引用同一个很长的原值时放大内存。普通文本仍使用原来的前缀窗口。
const (
	maxStructuredTextBytes = 4 << 20
	// 限制一次响应中由映射还原产生的 JSON 字节总量，避免多个字段各自合法却在聚合时放大内存。
	maxStructuredRestoredBytes = 8 << 20
)

const (
	structuredOrphan    = "structured_output_orphan"
	structuredTooLarge  = "structured_output_too_large"
	structuredUncertain = "structured_output_unverifiable"
)

func structuredRestoreError(stats *RestoreStats, tokens []string, reason string) error {
	if len(tokens) > 0 {
		stats.OrphanCount += len(tokens)
		stats.OrphanBlocked = true
	}
	return newOrphanPlaceholderError(tokens, "", "", "", reason)
}

// restoreStructuredText 只在解码后的 JSON 字符串值中还原，重新编码变更过的
// 字符串，避免原值中的引号、换行等改变 JSON 结构。逐字符串扫描而不是解码到
// map，还能检查重复键之前的值；键名不还原，存在占位符即阻断。
func (c *restoreContext) restoreStructuredText(raw string) (string, error) {
	if len(raw) > maxStructuredTextBytes {
		return "", structuredRestoreError(&c.stats, nil, structuredTooLarge)
	}
	if indexFoldASCII(raw, PlaceholderPrefix, 0) < 0 && !strings.Contains(raw, `\`) {
		return raw, nil
	}
	if !json.Valid([]byte(raw)) {
		if tokens := findResidualOrphans(raw); len(tokens) > 0 {
			return "", structuredRestoreError(&c.stats, tokens, structuredOrphan)
		}
		// 含转义但不是完整 JSON 时无法确认是否拼出了孤儿占位符。
		if strings.Contains(raw, `\`) {
			return "", structuredRestoreError(&c.stats, nil, structuredUncertain)
		}
		return raw, nil
	}

	var out strings.Builder
	last := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		start := i
		for i++; raw[i] != '"'; i++ {
			if raw[i] == '\\' {
				i++
			}
		}
		literal := raw[start : i+1]
		if indexFoldASCII(literal, PlaceholderPrefix, 0) < 0 && !strings.Contains(literal, `\`) {
			continue
		}
		var text string
		if err := json.Unmarshal([]byte(literal), &text); err != nil {
			return "", structuredRestoreError(&c.stats, nil, structuredUncertain)
		}
		if strings.HasPrefix(strings.TrimLeft(raw[i+1:], " \t\r\n"), ":") {
			if tokens := findResidualOrphans(text); len(tokens) > 0 {
				return "", structuredRestoreError(&c.stats, tokens, structuredOrphan)
			}
			continue
		}
		restored, n, err := c.restoreStructuredString(text)
		if err != nil {
			return "", err
		}
		if n == 0 {
			continue
		}
		encoded, err := marshalJSONNoHTML(restored)
		if err != nil {
			return "", err
		}
		if out.Len()+start-last+len(encoded) > maxStructuredTextBytes {
			return "", structuredRestoreError(&c.stats, nil, structuredTooLarge)
		}
		out.WriteString(raw[last:start])
		out.Write(encoded)
		last = i + 1
		c.stats.RestoredCount += n
	}
	if last == 0 {
		return raw, nil
	}
	size := out.Len() + len(raw) - last
	if size > maxStructuredTextBytes || size > maxStructuredRestoredBytes-c.structuredRestoredBytes {
		return "", structuredRestoreError(&c.stats, nil, structuredTooLarge)
	}
	out.WriteString(raw[last:])
	c.structuredRestoredBytes += size
	return out.String(), nil
}

func (c *restoreContext) restoreStructuredString(text string) (string, int, error) {
	var out strings.Builder
	var tokens []string
	last, count := 0, 0
	for next := 0; ; {
		start := indexFoldASCII(text, PlaceholderPrefix, next)
		if start < 0 {
			break
		}
		end, token, ok := matchPlaceholderTokenAt(text, start)
		if !ok {
			next = start + len(PlaceholderPrefix)
			continue
		}
		next = end
		cls := classifyPlaceholderToken(token)
		if cls.parsed && !cls.isMask {
			if original, found := LookupRestore(token, c.table, c.vault); found {
				if out.Len()+start-last+len(original) > maxStructuredTextBytes {
					return "", 0, structuredRestoreError(&c.stats, nil, structuredTooLarge)
				}
				out.WriteString(text[last:start])
				out.WriteString(original)
				last = end
				count++
				continue
			}
		}
		if cls.placeholderShape {
			tokens = append(tokens, token)
		}
	}
	if len(tokens) > 0 {
		return "", 0, structuredRestoreError(&c.stats, tokens, structuredOrphan)
	}
	if count == 0 {
		return text, 0, nil
	}
	if out.Len()+len(text)-last > maxStructuredTextBytes {
		return "", 0, structuredRestoreError(&c.stats, nil, structuredTooLarge)
	}
	out.WriteString(text[last:])
	if tokens := findResidualOrphans(out.String()); len(tokens) > 0 {
		return "", 0, structuredRestoreError(&c.stats, tokens, structuredOrphan)
	}
	return out.String(), count, nil
}

func structuredErrorMessage(reason string, count int) string {
	switch reason {
	case structuredTooLarge:
		return "redaction: 结构化输出超过脱敏校验缓冲上限，已阻断"
	case structuredUncertain:
		return "redaction: 结构化输出无法安全校验，已阻断"
	default:
		return fmt.Sprintf("redaction: 结构化输出包含不可还原的占位符/掩码，共 %d 个，已阻断", count)
	}
}
