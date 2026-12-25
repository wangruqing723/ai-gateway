package redaction

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Layer 2 语义检测的默认参数。
const (
	// DefaultSemanticTimeout 是单次语义检测请求的默认超时（与配置默认 4000ms 对齐）。
	DefaultSemanticTimeout = 4 * time.Second
	// DefaultSemanticCacheTTL 是文本块级语义结果缓存的默认 TTL。
	DefaultSemanticCacheTTL = 10 * time.Minute
	// DefaultSemanticCacheMaxEntries 是文本块级语义结果缓存的默认 LRU 上限。
	DefaultSemanticCacheMaxEntries = 2000
	// maxSemanticResponseBytes 是语义后端响应体的安全读取上限。
	maxSemanticResponseBytes = 4 << 20
	// semanticSourceNER 与 semanticSourceProvider 是 Layer 2 区间来源标记。
	semanticSourceNER      = "layer2:ner_http"
	semanticSourceProvider = "layer2:provider"
)

// SemanticDetector 是 Layer 2 语义检测适配器接口。
// 输入按顺序排列的待扫描文本，返回与 texts 等长的区间切片；
// 每个 Span 的 Start/End 是对应文本的 UTF-8 字节偏移。
type SemanticDetector interface {
	Detect(ctx context.Context, texts []string) ([][]Span, error)
}

// semanticFallbackProvider 是可选接口：
// 语义检测后端声明失败时是否降级为仅使用 Layer 1 规则检测。
type semanticFallbackProvider interface {
	FallbackToRules() bool
}

// semanticAllowsFallback 判断语义检测器是否允许失败后降级到 Layer 1。
func semanticAllowsFallback(d SemanticDetector) bool {
	if d == nil {
		return false
	}
	if p, ok := d.(semanticFallbackProvider); ok {
		return p.FallbackToRules()
	}
	return false
}

// --- 适配器 B：专用 NER HTTP 服务 ---

// NERHTTPOptions 是 NERHTTPDetector 的构造参数。
type NERHTTPOptions struct {
	// Endpoint 是本地 / 内网 NER 端点 URL。
	Endpoint string
	// Timeout 是单次检测超时；<=0 时使用 DefaultSemanticTimeout。
	Timeout time.Duration
	// MinScore 是置信度阈值；<=0 表示不过滤。
	MinScore float64
	// Client 可注入自定义 HTTP 客户端（含 Transport / 测试桩）。
	Client *http.Client
	// FallbackToRules 表示语义层失败时是否允许降级仅走 Layer 1。
	FallbackToRules bool
}

// NERHTTPDetector 调用本地 / 内网 NER HTTP 服务识别自然语言实体。
// 优先使用简洁批量格式 {"texts":[...]} -> {"entities":[[...]]}，
// 不兼容时回退到 Presidio 单文本 /analyze 格式。
type NERHTTPDetector struct {
	Endpoint string
	Timeout  time.Duration
	// TimeoutMs 是 timeoutMs 配置形态的兼容字段；Timeout 为 0 时使用。
	TimeoutMs int
	MinScore  float64
	Client    *http.Client
	// HTTPClient 是 Client 的兼容别名；Client 为 nil 时使用。
	HTTPClient *http.Client
	// Fallback 对应配置 fallbackToRules；字段名避开同名访问器方法。
	Fallback bool
}

// NewNERHTTPDetector 创建 NER HTTP 适配器。
func NewNERHTTPDetector(opts NERHTTPOptions) *NERHTTPDetector {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultSemanticTimeout
	}
	return &NERHTTPDetector{
		Endpoint: strings.TrimSpace(opts.Endpoint),
		Timeout:  timeout,
		MinScore: opts.MinScore,
		Client:   opts.Client,
		Fallback: opts.FallbackToRules,
	}
}

// FallbackToRules 实现 semanticFallbackProvider。
func (d *NERHTTPDetector) FallbackToRules() bool {
	return d != nil && d.Fallback
}

func (d *NERHTTPDetector) timeout() time.Duration {
	if d == nil {
		return DefaultSemanticTimeout
	}
	if d.Timeout > 0 {
		return d.Timeout
	}
	if d.TimeoutMs > 0 {
		return time.Duration(d.TimeoutMs) * time.Millisecond
	}
	return DefaultSemanticTimeout
}

func (d *NERHTTPDetector) httpClient() *http.Client {
	if d == nil {
		return nil
	}
	if d.Client != nil {
		return d.Client
	}
	return d.HTTPClient
}

// errNERBatchUnsupported 表示端点不接受简洁批量格式，可回退 Presidio 单文本格式。
var errNERBatchUnsupported = errors.New("redaction: NER 端点不支持批量格式")

type nerEntity struct {
	Start      int     `json:"start"`
	End        int     `json:"end"`
	Label      string  `json:"label"`
	EntityType string  `json:"entity_type"`
	Type       string  `json:"type"`
	Score      float64 `json:"score"`
}

// Detect 实现 SemanticDetector。
func (d *NERHTTPDetector) Detect(ctx context.Context, texts []string) ([][]Span, error) {
	if d == nil || d.Endpoint == "" {
		return nil, errors.New("redaction: NER 语义检测端点未配置")
	}
	if len(texts) == 0 {
		return [][]Span{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()

	if d.isPresidioAnalyzeEndpoint() {
		return d.detectPresidio(ctx, texts)
	}
	spans, err := d.detectBatch(ctx, texts)
	if err == nil {
		return spans, nil
	}
	if !errors.Is(err, errNERBatchUnsupported) {
		return nil, err
	}
	// 批量格式不被接受时回退 Presidio 单文本 /analyze 形态。
	return d.detectPresidio(ctx, texts)
}

func (d *NERHTTPDetector) isPresidioAnalyzeEndpoint() bool {
	u, err := url.Parse(d.Endpoint)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimRight(u.Path, "/"), "/analyze")
}

func (d *NERHTTPDetector) presidioEndpoint() string {
	u, err := url.Parse(d.Endpoint)
	if err != nil {
		return d.Endpoint
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/analyze"
		return u.String()
	}
	return d.Endpoint
}

func (d *NERHTTPDetector) detectBatch(ctx context.Context, texts []string) ([][]Span, error) {
	status, data, err := d.postJSON(ctx, d.Endpoint, map[string]any{"texts": texts})
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		switch status {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed,
			http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
			return nil, errNERBatchUnsupported
		default:
			return nil, fmt.Errorf("redaction: NER 批量接口返回 HTTP %d", status)
		}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, errNERBatchUnsupported
	}
	rawEntities, ok := top["entities"]
	if !ok {
		return nil, errNERBatchUnsupported
	}
	var perText [][]nerEntity
	if err := json.Unmarshal(rawEntities, &perText); err != nil {
		return nil, errNERBatchUnsupported
	}
	if len(perText) != len(texts) {
		return nil, fmt.Errorf("redaction: NER 批量返回文本数量不匹配（期望 %d，实际 %d）", len(texts), len(perText))
	}
	spans := make([][]Span, len(texts))
	for i := range texts {
		spans[i] = entitiesToSpans(perText[i], len(texts[i]), d.MinScore, semanticSourceNER)
	}
	return spans, nil
}

func (d *NERHTTPDetector) detectPresidio(ctx context.Context, texts []string) ([][]Span, error) {
	endpoint := d.presidioEndpoint()
	spans := make([][]Span, len(texts))
	for i, text := range texts {
		status, data, err := d.postJSON(ctx, endpoint, map[string]any{
			"text":     text,
			"language": "en",
		})
		if err != nil {
			return nil, err
		}
		if status < 200 || status >= 300 {
			return nil, fmt.Errorf("redaction: Presidio 接口返回 HTTP %d", status)
		}
		ents, err := parsePresidioResponse(data)
		if err != nil {
			return nil, err
		}
		spans[i] = entitiesToSpans(ents, len(text), d.MinScore, semanticSourceNER)
	}
	return spans, nil
}

// parsePresidioResponse 兼容 Presidio 顶层数组或 {"entities":[...]} 包装。
func parsePresidioResponse(data []byte) ([]nerEntity, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("redaction: Presidio 响应为空")
	}
	if trimmed[0] == '[' {
		var ents []nerEntity
		if err := json.Unmarshal(trimmed, &ents); err != nil {
			return nil, fmt.Errorf("redaction: 解析 Presidio 响应失败: %w", err)
		}
		return ents, nil
	}
	var wrapper struct {
		Entities []nerEntity `json:"entities"`
	}
	if err := json.Unmarshal(trimmed, &wrapper); err != nil {
		return nil, fmt.Errorf("redaction: 解析 Presidio 响应失败: %w", err)
	}
	return wrapper.Entities, nil
}

func entitiesToSpans(ents []nerEntity, textLen int, minScore float64, source string) []Span {
	out := make([]Span, 0, len(ents))
	for _, ent := range ents {
		if minScore > 0 && ent.Score < minScore {
			continue
		}
		start, end := ent.Start, ent.End
		if start < 0 {
			start = 0
		}
		if end > textLen {
			end = textLen
		}
		if start >= end {
			continue
		}
		label := ent.Label
		if label == "" {
			label = ent.EntityType
		}
		if label == "" {
			label = ent.Type
		}
		out = append(out, Span{
			Start:    start,
			End:      end,
			Kind:     normalizeKind(label),
			Action:   ActionMask,
			Source:   source,
			Priority: 15,
		})
	}
	return out
}

func (d *NERHTTPDetector) postJSON(ctx context.Context, endpoint string, payload any) (int, []byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, fmt.Errorf("redaction: 编码 NER 请求失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("redaction: 构造 NER 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	client := d.httpClient()
	if client == nil {
		client = &http.Client{Timeout: d.timeout()}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("redaction: NER 请求失败: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSemanticResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("redaction: 读取 NER 响应失败: %w", err)
	}
	if len(data) > maxSemanticResponseBytes {
		return resp.StatusCode, nil, errors.New("redaction: NER 响应超过大小上限")
	}
	return resp.StatusCode, data, nil
}

// --- 适配器 A：复用本地 / 内网 Provider LLM ---

// ProviderLLMOptions 是 ProviderLLMDetector 的构造参数。
type ProviderLLMOptions struct {
	// Format 是上游协议：openai-chat（兼容 openai）/ anthropic / gemini。
	Format string
	// BaseURL 是 Provider 基址（与网关 Provider.baseUrl 语义一致）。
	BaseURL string
	Model   string
	APIKey  string
	// Timeout 是单次语义抽取超时；<=0 时使用 DefaultSemanticTimeout。
	Timeout time.Duration
	// MinScore 可选：LLM 返回 score 时按阈值过滤；<=0 不过滤。
	MinScore float64
	// Client 可注入自定义 HTTP 客户端。
	Client *http.Client
	// FallbackToRules 表示语义层失败时是否允许降级仅走 Layer 1。
	FallbackToRules bool
	// Complete 可选注入回调：直接返回模型原始文本输出（期望是结构化 JSON）。
	// 非空时优先于标准 HTTP 调用，便于测试与自定义推理端点。
	Complete func(ctx context.Context, prompt string) (string, error)
}

// ProviderLLMDetector 复用本地 / 内网 LLM 做结构化实体抽取。
// LLM 只返回实体原文与类别，适配器再在原文中定位全部出现位置生成 Span，杜绝模型幻觉偏移。
type ProviderLLMDetector struct {
	Format  string
	BaseURL string
	Model   string
	APIKey  string
	Timeout time.Duration
	// TimeoutMs 是 timeoutMs 配置形态的兼容字段；Timeout 为 0 时使用。
	TimeoutMs int
	MinScore  float64
	Client    *http.Client
	// HTTPClient 是 Client 的兼容别名；Client 为 nil 时使用。
	HTTPClient *http.Client
	Fallback   bool
	Complete   func(ctx context.Context, prompt string) (string, error)
}

// NewProviderLLMDetector 创建 LLM 语义检测适配器。
func NewProviderLLMDetector(opts ProviderLLMOptions) *ProviderLLMDetector {
	format := strings.ToLower(strings.TrimSpace(opts.Format))
	if format == "openai" {
		format = "openai-chat"
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultSemanticTimeout
	}
	return &ProviderLLMDetector{
		Format:   format,
		BaseURL:  strings.TrimSpace(opts.BaseURL),
		Model:    strings.TrimSpace(opts.Model),
		APIKey:   opts.APIKey,
		Timeout:  timeout,
		MinScore: opts.MinScore,
		Client:   opts.Client,
		Fallback: opts.FallbackToRules,
		Complete: opts.Complete,
	}
}

// FallbackToRules 实现 semanticFallbackProvider。
func (d *ProviderLLMDetector) FallbackToRules() bool {
	return d != nil && d.Fallback
}

func (d *ProviderLLMDetector) timeout() time.Duration {
	if d == nil {
		return DefaultSemanticTimeout
	}
	if d.Timeout > 0 {
		return d.Timeout
	}
	if d.TimeoutMs > 0 {
		return time.Duration(d.TimeoutMs) * time.Millisecond
	}
	return DefaultSemanticTimeout
}

func (d *ProviderLLMDetector) httpClient() *http.Client {
	if d == nil {
		return nil
	}
	if d.Client != nil {
		return d.Client
	}
	return d.HTTPClient
}

// llmEntity 兼容多种 LLM 输出字段命名。
type llmEntity struct {
	Text     string  `json:"text"`
	Value    string  `json:"value"`
	Name     string  `json:"name"`
	Label    string  `json:"label"`
	Type     string  `json:"type"`
	Kind     string  `json:"kind"`
	Category string  `json:"category"`
	Score    float64 `json:"score"`
	// 部分模型返回占位符偏移；本适配器刻意忽略，只在原文中精确查找实体文本。
	Start int `json:"start"`
	End   int `json:"end"`
}

type semanticEntity struct {
	text  string
	label string
	score float64
}

func buildSemanticExtractionPrompt(texts []string) string {
	var b strings.Builder
	b.WriteString("You are a privacy entity extractor for an LLM gateway. ")
	b.WriteString("Extract sensitive natural-language entities from each numbered text: person names, customer or company names, ")
	b.WriteString("internal project code names, private addresses or locations, account identifiers, and other non-public proper nouns. ")
	b.WriteString("Do not extract generic technical terms, library names, programming keywords, or common words.\n")
	b.WriteString("Return ONLY a JSON object with shape ")
	b.WriteString(`{"entities":[{"text":"exact substring copied verbatim from the input","label":"PERSON|ORG|PROJECT|ADDRESS|OTHER","score":0.0}]}. `)
	b.WriteString("Every text value MUST be an exact substring of one of the input texts; never translate, normalize, or invent entities. ")
	b.WriteString("If nothing is sensitive, return {\"entities\":[]}.\n")
	for i, text := range texts {
		fmt.Fprintf(&b, "\n[TEXT %d]\n%s\n[/TEXT %d]\n", i+1, text, i+1)
	}
	return b.String()
}

// Detect 实现 SemanticDetector。
func (d *ProviderLLMDetector) Detect(ctx context.Context, texts []string) ([][]Span, error) {
	if d == nil {
		return nil, errors.New("redaction: LLM 语义检测器未配置")
	}
	if len(texts) == 0 {
		return [][]Span{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()

	prompt := buildSemanticExtractionPrompt(texts)
	var output string
	var err error
	if d.Complete != nil {
		output, err = d.Complete(ctx, prompt)
	} else {
		output, err = d.httpComplete(ctx, prompt)
	}
	if err != nil {
		return nil, err
	}
	entities, err := parseSemanticEntities(output)
	if err != nil {
		return nil, err
	}
	spans := make([][]Span, len(texts))
	for i, text := range texts {
		spans[i] = locateEntitySpans(text, entities, d.MinScore)
	}
	return spans, nil
}

// parseSemanticEntities 解析 LLM 输出的结构化 JSON；容忍 Markdown 代码围栏与常见字段别名。
func parseSemanticEntities(output string) ([]semanticEntity, error) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return nil, errors.New("redaction: 语义模型返回空响应")
	}
	// 去掉 ```json ... ``` 代码围栏。
	if strings.HasPrefix(trimmed, "```") {
		if idx := strings.Index(trimmed, "\n"); idx >= 0 {
			trimmed = trimmed[idx+1:]
		} else {
			trimmed = strings.TrimPrefix(trimmed, "```")
		}
		trimmed = strings.TrimSpace(trimmed)
		trimmed = strings.TrimSuffix(trimmed, "```")
		trimmed = strings.TrimSpace(trimmed)
	}

	var rawEntities []llmEntity
	if err := decodeEntitiesJSON(trimmed, &rawEntities); err != nil {
		return nil, fmt.Errorf("redaction: 解析语义模型响应失败（需为 JSON 实体列表）")
	}
	out := make([]semanticEntity, 0, len(rawEntities))
	seen := make(map[string]struct{}, len(rawEntities))
	for _, ent := range rawEntities {
		text := firstNonEmpty(ent.Text, ent.Value, ent.Name)
		if text == "" {
			continue
		}
		label := firstNonEmpty(ent.Label, ent.Type, ent.Kind, ent.Category)
		if label == "" {
			label = KindEntity
		}
		normLabel := normalizeKind(label)
		key := text + "\x00" + normLabel
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, semanticEntity{
			text:  text,
			label: normLabel,
			score: ent.Score,
		})
	}
	return out, nil
}

func decodeEntitiesJSON(payload string, out *[]llmEntity) error {
	// 形态一：{"entities":[...]}
	var wrapper struct {
		Entities []llmEntity `json:"entities"`
	}
	if err := json.Unmarshal([]byte(payload), &wrapper); err == nil && wrapper.Entities != nil {
		*out = wrapper.Entities
		return nil
	}
	// 形态二：直接数组 [...]
	var list []llmEntity
	if err := json.Unmarshal([]byte(payload), &list); err == nil {
		*out = list
		return nil
	}
	// 形态三：模型在 JSON 前后夹带说明文字时截取首尾括号重试。
	start := strings.IndexByte(payload, '{')
	end := strings.LastIndexByte(payload, '}')
	if start >= 0 && end > start {
		if err := json.Unmarshal([]byte(payload[start:end+1]), &wrapper); err == nil && wrapper.Entities != nil {
			*out = wrapper.Entities
			return nil
		}
	}
	return errors.New("invalid semantic entity JSON")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// locateEntitySpans 在原文中精确查找实体文本的全部出现位置，
// 完全不使用 LLM 可能幻觉的字符偏移。
func locateEntitySpans(text string, entities []semanticEntity, minScore float64) []Span {
	if text == "" || len(entities) == 0 {
		return nil
	}
	var spans []Span
	for _, ent := range entities {
		if ent.text == "" {
			continue
		}
		if minScore > 0 && ent.score > 0 && ent.score < minScore {
			continue
		}
		search := 0
		for search <= len(text)-len(ent.text) {
			idx := strings.Index(text[search:], ent.text)
			if idx < 0 {
				break
			}
			start := search + idx
			end := start + len(ent.text)
			spans = append(spans, Span{
				Start:    start,
				End:      end,
				Kind:     normalizeKind(ent.label),
				Action:   ActionMask,
				Source:   semanticSourceProvider,
				Priority: 15,
			})
			// 前进一个字节以覆盖重叠出现位置；占用由引擎统一合并去重。
			search = start + 1
		}
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].Start != spans[j].Start {
			return spans[i].Start < spans[j].Start
		}
		if spans[i].End != spans[j].End {
			return spans[i].End > spans[j].End
		}
		return spans[i].Kind < spans[j].Kind
	})
	return spans
}

func normalizeLLMBaseURL(base string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	return strings.TrimRight(base, "/")
}

func (d *ProviderLLMDetector) endpointURL() (string, error) {
	base := normalizeLLMBaseURL(d.BaseURL)
	if base == "" {
		return "", errors.New("redaction: 语义模型 Provider 未配置 baseUrl")
	}
	switch d.Format {
	case "openai-chat":
		if strings.HasSuffix(base, "/chat/completions") {
			return base, nil
		}
		if strings.HasSuffix(base, "/v1") {
			return base + "/chat/completions", nil
		}
		return base + "/v1/chat/completions", nil
	case "anthropic":
		if strings.HasSuffix(base, "/messages") {
			return base, nil
		}
		if strings.HasSuffix(base, "/v1") {
			return base + "/messages", nil
		}
		return base + "/v1/messages", nil
	case "gemini":
		if strings.Contains(base, ":generateContent") {
			return base, nil
		}
		for _, version := range []string{"/v1", "/v1beta", "/v1alpha"} {
			if strings.HasSuffix(base, version) {
				model := strings.TrimPrefix(d.Model, "models/")
				return base + "/models/" + url.PathEscape(model) + ":generateContent", nil
			}
		}
		model := strings.TrimPrefix(d.Model, "models/")
		return base + "/v1beta/models/" + url.PathEscape(model) + ":generateContent", nil
	default:
		return "", fmt.Errorf("redaction: 不支持的语义模型上游协议 %q", d.Format)
	}
}

func (d *ProviderLLMDetector) httpComplete(ctx context.Context, prompt string) (string, error) {
	endpoint, err := d.endpointURL()
	if err != nil {
		return "", err
	}
	var payload any
	headers := map[string]string{}
	switch d.Format {
	case "openai-chat":
		payload = map[string]any{
			"model": d.Model,
			"messages": []any{
				map[string]any{"role": "user", "content": prompt},
			},
			"temperature": 0,
			"stream":      false,
		}
		if d.APIKey != "" {
			headers["Authorization"] = "Bearer " + d.APIKey
		}
	case "anthropic":
		payload = map[string]any{
			"model":      d.Model,
			"max_tokens": 2048,
			"messages": []any{
				map[string]any{"role": "user", "content": prompt},
			},
		}
		if d.APIKey != "" {
			headers["x-api-key"] = d.APIKey
			// 与网关转发路径保持一致：同时携带 Bearer 以兼容只认 Authorization 的本地中转。
			headers["Authorization"] = "Bearer " + d.APIKey
		}
		headers["anthropic-version"] = "2023-06-01"
	case "gemini":
		payload = map[string]any{
			"contents": []any{
				map[string]any{
					"role":  "user",
					"parts": []any{map[string]any{"text": prompt}},
				},
			},
			"generationConfig": map[string]any{"temperature": 0},
		}
		if d.APIKey != "" {
			headers["x-goog-api-key"] = d.APIKey
		}
	default:
		return "", fmt.Errorf("redaction: 不支持的语义模型上游协议 %q", d.Format)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("redaction: 编码语义模型请求失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("redaction: 构造语义模型请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := d.httpClient()
	if client == nil {
		client = &http.Client{Timeout: d.timeout()}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("redaction: 语义模型请求失败: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSemanticResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("redaction: 读取语义模型响应失败: %w", err)
	}
	if len(data) > maxSemanticResponseBytes {
		return "", errors.New("redaction: 语义模型响应超过大小上限")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("redaction: 语义模型返回 HTTP %d", resp.StatusCode)
	}
	return parseLLMCompletion(d.Format, data)
}

func parseLLMCompletion(format string, data []byte) (string, error) {
	switch format {
	case "openai-chat":
		var resp struct {
			Choices []struct {
				Message struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
				Text string `json:"text"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return "", errors.New("redaction: 解析语义模型响应失败")
		}
		if len(resp.Choices) == 0 {
			return "", errors.New("redaction: 语义模型响应缺少 choices")
		}
		content, err := decodeMessageContent(resp.Choices[0].Message.Content)
		if err != nil {
			return "", err
		}
		if content == "" {
			content = resp.Choices[0].Text
		}
		if content == "" {
			return "", errors.New("redaction: 语义模型响应内容为空")
		}
		return content, nil
	case "anthropic":
		var resp struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return "", errors.New("redaction: 解析语义模型响应失败")
		}
		var b strings.Builder
		for _, block := range resp.Content {
			if block.Type == "" || block.Type == "text" {
				b.WriteString(block.Text)
			}
		}
		if b.Len() == 0 {
			return "", errors.New("redaction: 语义模型响应内容为空")
		}
		return b.String(), nil
	case "gemini":
		var resp struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return "", errors.New("redaction: 解析语义模型响应失败")
		}
		if len(resp.Candidates) == 0 {
			return "", errors.New("redaction: 语义模型响应缺少 candidates")
		}
		var b strings.Builder
		for _, part := range resp.Candidates[0].Content.Parts {
			b.WriteString(part.Text)
		}
		if b.Len() == 0 {
			return "", errors.New("redaction: 语义模型响应内容为空")
		}
		return b.String(), nil
	default:
		return "", fmt.Errorf("redaction: 不支持的语义模型上游协议 %q", format)
	}
}

func decodeMessageContent(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", errors.New("redaction: 解析语义模型响应失败")
		}
		return s, nil
	}
	if trimmed[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return "", errors.New("redaction: 解析语义模型响应失败")
		}
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "" || p.Type == "text" || p.Type == "output_text" {
				b.WriteString(p.Text)
			}
		}
		return b.String(), nil
	}
	return "", errors.New("redaction: 语义模型响应 content 类型非法")
}

// --- 文本块级 SHA-256 偏移缓存装饰器 ---

type semanticCacheEntry struct {
	hash      string
	spans     []Span
	expiresAt time.Time
	elem      *list.Element
}

// CachedSemanticDetector 按文本 SHA-256 缓存 Layer 2 识别区间（TTL 10 分钟、LRU 2000 项）。
// 仅缓存 (start, end, kind...) 偏移，不缓存任何明文。
type CachedSemanticDetector struct {
	inner      SemanticDetector
	ttl        time.Duration
	maxEntries int
	// Now 可注入假时钟用于测试过期；nil 时使用 time.Now。
	Now func() time.Time

	mu      sync.Mutex
	entries map[string]*semanticCacheEntry
	order   *list.List
}

// NewCachedSemanticDetector 创建缓存装饰器；ttl / maxEntries <=0 时使用默认值。
func NewCachedSemanticDetector(inner SemanticDetector, ttl time.Duration, maxEntries int) *CachedSemanticDetector {
	if ttl <= 0 {
		ttl = DefaultSemanticCacheTTL
	}
	if maxEntries <= 0 {
		maxEntries = DefaultSemanticCacheMaxEntries
	}
	return &CachedSemanticDetector{
		inner:      inner,
		ttl:        ttl,
		maxEntries: maxEntries,
		entries:    make(map[string]*semanticCacheEntry),
		order:      list.New(),
	}
}

// FallbackToRules 透传下游检测器的降级策略声明。
func (c *CachedSemanticDetector) FallbackToRules() bool {
	if c == nil {
		return false
	}
	return semanticAllowsFallback(c.inner)
}

// Inner 返回被装饰的语义检测器，供外层按需取回配置元信息。
func (c *CachedSemanticDetector) Inner() SemanticDetector {
	if c == nil {
		return nil
	}
	return c.inner
}

func (c *CachedSemanticDetector) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func textSHA256Key(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func cloneSpans(in []Span) []Span {
	if len(in) == 0 {
		return nil
	}
	out := make([]Span, len(in))
	copy(out, in)
	return out
}

// Detect 实现 SemanticDetector：命中缓存的文本不再调用下游，仅对未命中文本批量扫描。
func (c *CachedSemanticDetector) Detect(ctx context.Context, texts []string) ([][]Span, error) {
	out := make([][]Span, len(texts))
	if len(texts) == 0 {
		return out, nil
	}
	if c == nil || c.inner == nil {
		return nil, errors.New("redaction: 语义缓存未绑定下游检测器")
	}
	now := c.now()

	missOrder := make([]string, 0)
	missText := make(map[string]string)
	missIndexes := make(map[string][]int)
	missSeen := make(map[string]struct{})

	c.mu.Lock()
	for i, text := range texts {
		hash := textSHA256Key(text)
		if ent := c.getLocked(hash, now); ent != nil {
			out[i] = cloneSpans(ent.spans)
			continue
		}
		if _, seen := missSeen[hash]; !seen {
			missSeen[hash] = struct{}{}
			missOrder = append(missOrder, hash)
			missText[hash] = text
		}
		missIndexes[hash] = append(missIndexes[hash], i)
	}
	c.mu.Unlock()

	if len(missOrder) == 0 {
		return out, nil
	}
	missTexts := make([]string, len(missOrder))
	for i, hash := range missOrder {
		missTexts[i] = missText[hash]
	}
	batch, err := c.inner.Detect(ctx, missTexts)
	if err != nil {
		return nil, err
	}
	if len(batch) != len(missTexts) {
		return nil, fmt.Errorf("redaction: 语义检测器返回区间数量不匹配（期望 %d，实际 %d）", len(missTexts), len(batch))
	}
	now = c.now()
	c.mu.Lock()
	for i, hash := range missOrder {
		c.putLocked(hash, cloneSpans(batch[i]), now)
	}
	c.mu.Unlock()
	for i, hash := range missOrder {
		for _, idx := range missIndexes[hash] {
			out[idx] = cloneSpans(batch[i])
		}
	}
	return out, nil
}

func (c *CachedSemanticDetector) getLocked(hash string, now time.Time) *semanticCacheEntry {
	ent, ok := c.entries[hash]
	if !ok {
		return nil
	}
	if !now.Before(ent.expiresAt) {
		if ent.elem != nil {
			c.order.Remove(ent.elem)
		}
		delete(c.entries, hash)
		return nil
	}
	if ent.elem != nil {
		c.order.MoveToFront(ent.elem)
	}
	return ent
}

func (c *CachedSemanticDetector) putLocked(hash string, spans []Span, now time.Time) {
	expires := now.Add(c.ttl)
	if ent, ok := c.entries[hash]; ok {
		ent.spans = spans
		ent.expiresAt = expires
		if ent.elem != nil {
			c.order.MoveToFront(ent.elem)
		}
		return
	}
	ent := &semanticCacheEntry{hash: hash, spans: spans, expiresAt: expires}
	ent.elem = c.order.PushFront(ent)
	c.entries[hash] = ent
	for i := 0; i < 4 && c.order.Len() > 0; i++ {
		back := c.order.Back()
		be := back.Value.(*semanticCacheEntry)
		if !now.Before(be.expiresAt) {
			c.order.Remove(back)
			delete(c.entries, be.hash)
			continue
		}
		break
	}
	for c.order.Len() > c.maxEntries {
		back := c.order.Back()
		be := back.Value.(*semanticCacheEntry)
		c.order.Remove(back)
		delete(c.entries, be.hash)
	}
}

// Len 返回当前未过期的缓存条目数（顺带清理过期项）。
func (c *CachedSemanticDetector) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for e := c.order.Back(); e != nil; {
		prev := e.Prev()
		ent := e.Value.(*semanticCacheEntry)
		if !now.Before(ent.expiresAt) {
			c.order.Remove(e)
			delete(c.entries, ent.hash)
		}
		e = prev
	}
	return len(c.entries)
}

// Clear 清空语义偏移缓存并返回清空前的条目数。
func (c *CachedSemanticDetector) Clear() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.entries)
	c.entries = make(map[string]*semanticCacheEntry)
	c.order = list.New()
	return n
}
