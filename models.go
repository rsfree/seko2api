package main

// models.go — 模型注册表类型 + size / quality / background 语义映射（纯函数，无网络/无全局状态）。
//
// 取值全部来自对 seko.sensetime.com 的实测（stories/settings 解密结果 + 画布节点底栏报价）：
//   图片模型全表（32 个，含 auto）见 image_models.go；逐字段来源见 docs/upstream/seko-image-models.md
//   visionRatios:        9:16=2, 16:9=1, 3:4=4, 4:3=3, 21:9=5, 1:1=6
//   imageResolutions:    2=1K, 3=2K, 4=3K, 5=4K（各模型 supportResolutionType 不同）
//   imageBackgroundTypes: 1=auto, 2=opaque(保留背景), 3=transparent(透明背景)
//   imageQualities:      1=low, 2=medium(默认), 3=high, 4=xhigh, 5=max（仅部分模型 supportImageQuality）
//   sky-nano-banana-3:   对外主名 seko-nb3（默认模型）；历史促销「限时25折」2026-12-14 20:00 ~ 2026-12-22 23:59:59（+08）已结束

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

type RatioDef struct {
	Name string
	ID   int
	W    int // 比例分子
	H    int
}

// ratios 顺序与站点 settings 的 visionRatios 一致。
var ratios = []RatioDef{
	{Name: "9:16", ID: 2, W: 9, H: 16},
	{Name: "16:9", ID: 1, W: 16, H: 9},
	{Name: "3:4", ID: 4, W: 3, H: 4},
	{Name: "4:3", ID: 3, W: 4, H: 3},
	{Name: "21:9", ID: 5, W: 21, H: 9},
	{Name: "1:1", ID: 6, W: 1, H: 1},
}

type ResDef struct {
	Name string
	Type int // resolutionType（imageResolutions.id）
}

var resolutions = []ResDef{
	{Name: "1K", Type: 2},
	{Name: "2K", Type: 3},
	{Name: "4K", Type: 5},
}

var (
	bgAuto        = 1
	bgOpaque      = 2
	bgTransparent = 3
)

// promoEndAt 是 NB3「限时25折」促销的截止时刻（settings.promotions.imageModelPromotion
// 里 sky-nano-banana-3 的 endTime=1797955199999）。过期后按原价计。
var promoEndAt = time.UnixMilli(1797955199999)

type ModelDef struct {
	Name        string   // 对外主名，例如 seko-nb3 / sky-gpt-image-2.6-flare
	Aliases     []string // 别名（大小写不敏感）；Upstream code 本身也自动可匹配
	Upstream    string   // 站点模型 code（settings.imageModels[].code）
	DisplayName string   // 站点 modelName（界面展示名）
	Desc        string   // 站点 desc（模型卖点一句话）
	Family      string   // "image"
	// Standard = 站点 supportStandardImage：false 表示该模型不进标准生图下拉（短剧 / 多格等专用模式）。
	Standard       bool
	RatioIDs       []int // 支持的 visionRatioId（升序）
	ResTypes       []int // 支持的 resolutionType（升序）
	DefaultResType int   // 默认档位（size 省略或只给比例时使用）
	Counts         []int // 支持的一次生成张数（supportGenerationLimits）
	PromptMin      int
	PromptMax      int
	MaxRefs        int   // maxReferenceCount；0 = 不接受参考图（image 字段）
	MaxRefBytes    int64 // maxReferenceImageSizeBytes；0 = 用默认 7 MiB
	// 背景（supportImageBackgroundType）：空 = 该模型 gen-image 不接受 backgroundType
	Backgrounds []int
	DefaultBg   int
	// 画质（supportImageQuality）：空 = 该模型不接受 imageQuality；非空时默认 DefaultQuality
	Qualities      []int
	DefaultQuality int
	// 价格（单张积分，来自 settings.imageModels[].pointConsumption）
	Points        map[int]int         // resType → 积分（无画质档模型；质量模型里 imageQuality:null 的兜底条目）
	QualityPoints map[int]map[int]int // 质量模型：resType → qualityID → 积分
	// PromoPoints 是历史促销价（NB3「限时25折」；promoEndAt 之后自动失效）。
	PromoPoints map[int]int
}

func (m *ModelDef) Matches(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == strings.ToLower(m.Name) || n == strings.ToLower(m.Upstream) {
		return true
	}
	for _, a := range m.Aliases {
		if n == strings.ToLower(a) {
			return true
		}
	}
	return false
}

// SupportsQuality 该模型是否支持 imageQuality（画质档）。
func (m *ModelDef) SupportsQuality() bool { return len(m.Qualities) > 0 }

// SupportsBackground 该模型是否支持 backgroundType（背景档）。
func (m *ModelDef) SupportsBackground() bool { return len(m.Backgrounds) > 0 }

// EffectiveQuality 返回请求 quality（0 = 未指定）在该模型上实际生效的 qualityID（0 = 不下发 imageQuality）。
func (m *ModelDef) EffectiveQuality(quality int) int {
	if !m.SupportsQuality() {
		return 0
	}
	if quality == 0 {
		return m.DefaultQuality
	}
	return quality
}

// PointsFor 返回单张积分消耗。quality 仅对质量模型有意义（0 = 该模型的默认画质）。
// 促销期内（NB3 历史促销）优先促销价；质量模型先查 (res, quality) 二级表，缺该画质条目时回退无画质兜底价。
func (m *ModelDef) PointsFor(resType, quality int) int {
	if m.SupportsQuality() {
		q := m.EffectiveQuality(quality)
		if qs, ok := m.QualityPoints[resType]; ok {
			if p, ok := qs[q]; ok {
				return p
			}
		}
	}
	if p, ok := m.PromoPoints[resType]; ok && time.Now().Before(promoEndAt) {
		return p
	}
	if p, ok := m.Points[resType]; ok {
		return p
	}
	return 0
}

// ResNames 返回支持的档位名（升序，如 ["1K","2K","4K"]）。
func (m *ModelDef) ResNames() []string {
	out := make([]string, 0, len(m.ResTypes))
	for _, t := range m.ResTypes {
		if r, ok := resByType(t); ok {
			out = append(out, r.Name)
		}
	}
	return out
}

// RatioNames 返回支持的比例名（按 RatioIDs 顺序）。
func (m *ModelDef) RatioNames() []string {
	out := make([]string, 0, len(m.RatioIDs))
	for _, id := range m.RatioIDs {
		if r, ok := ratioByID(id); ok {
			out = append(out, r.Name)
		}
	}
	return out
}

// defaultResType 返回默认档位（配置缺失/不在支持列表时回退到首个支持档位，再回退 1K）。
func (m *ModelDef) defaultResType() int {
	if containsInt(m.ResTypes, m.DefaultResType) {
		return m.DefaultResType
	}
	if len(m.ResTypes) > 0 {
		return m.ResTypes[0]
	}
	return 2
}

func FindModel(name string) *ModelDef {
	for _, m := range Models {
		if m.Matches(name) {
			return m
		}
	}
	return nil
}

func ratioByName(name string) (RatioDef, bool) {
	for _, r := range ratios {
		if r.Name == name {
			return r, true
		}
	}
	return RatioDef{}, false
}

func ratioByID(id int) (RatioDef, bool) {
	for _, r := range ratios {
		if r.ID == id {
			return r, true
		}
	}
	return RatioDef{}, false
}

func resByName(name string) (ResDef, bool) {
	for _, r := range resolutions {
		if r.Name == name {
			return r, true
		}
	}
	return ResDef{}, false
}

func resByType(t int) (ResDef, bool) {
	for _, r := range resolutions {
		if r.Type == t {
			return r, true
		}
	}
	return ResDef{}, false
}

// SizePlan 是一次 size 解析的结果。
type SizePlan struct {
	Ratio   RatioDef
	Res     ResDef
	Pixels  bool   // 客户端给的是 WxH 像素
	WantW   int    // 客户端要求的像素（仅 Pixels 时有效）
	WantH   int    //
	Applied string // exact | ratio_only | native（响应时可能被实际尺寸改写为 exact）
}

// ParseSize 把 OpenAI 风格 size（以及比例 / 档位 / 组合写法）吸附到站点认的 (visionRatioId, resolutionType)。
//
// 支持的写法（空白/|/@/, 分隔的 token 组合均可）：
//
//	""             → 默认 1:1 · 模型默认档位（native）
//	"1K"/"2K"/"4K" → 档位；比例取 1:1
//	"16:9"         → 比例；档位取模型默认档位
//	"2K|16:9"      → 档位 + 比例
//	"1024x1024"    → 像素 → 取最接近的比例 + 按面积吸附档位
//
// 档位 / 比例超出该模型能力时返回错误（错误信息列出该模型支持的档位 / 比例）。
func ParseSize(raw string, m *ModelDef) (SizePlan, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	defRes := 2
	if m != nil {
		defRes = m.defaultResType()
	}
	if s == "" {
		return SizePlan{Ratio: mustRatio(6), Res: mustRes(defRes), Applied: "native"}, nil
	}
	plan := SizePlan{}
	haveRatio, haveRes := false, false

	tokens := strings.FieldsFunc(s, func(r rune) bool {
		switch r {
		case '|', '@', ',', ' ', '\t', '_':
			return true
		}
		return false
	})
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		// 档位
		if r, ok := resByName(strings.ToUpper(tok)); ok {
			plan.Res, haveRes = r, true
			continue
		}
		// 比例
		if rr, ok := ratioByName(tok); ok {
			plan.Ratio, haveRatio = rr, true
			continue
		}
		// 像素 WxH、W*H、W×H
		w, h, ok := parsePixels(tok)
		if !ok {
			w, h, ok = parsePixelsMul(tok)
		}
		if ok {
			if w > math.MaxInt/h {
				return plan, fmt.Errorf("pixel area is too large")
			}
			r := nearestRatio(w, h)
			plan.Ratio, haveRatio = r, true
			plan.Res, haveRes = resByArea(w*h), true
			plan.Pixels, plan.WantW, plan.WantH = true, w, h
			continue
		}
		return plan, fmt.Errorf("unsupported size token %q (use ratio like 16:9, tier like 2K, or WxH)", tok)
	}
	if !haveRatio {
		plan.Ratio = mustRatio(6) // 只给了档位 → 1:1
	}
	if !haveRes {
		plan.Res = mustRes(defRes) // 只给了比例 → 模型默认档位
	}
	// 模型能力检查
	if m != nil {
		if !containsInt(m.RatioIDs, plan.Ratio.ID) {
			return plan, fmt.Errorf("ratio %s not supported by %s (supported: %s)", plan.Ratio.Name, m.Name, strings.Join(m.RatioNames(), ", "))
		}
		if !containsInt(m.ResTypes, plan.Res.Type) {
			return plan, fmt.Errorf("resolution %s not supported by %s (supported: %s)", plan.Res.Name, m.Name, strings.Join(m.ResNames(), ", "))
		}
	}
	plan.Applied = "ratio_only" // 是否 exact 由实际尺寸决定
	return plan, nil
}

func mustRatio(id int) RatioDef {
	r, _ := ratioByID(id)
	return r
}

func mustRes(t int) ResDef {
	r, _ := resByType(t)
	return r
}

func parsePixels(tok string) (int, int, bool) {
	i := strings.IndexByte(tok, 'x')
	if i <= 0 || i == len(tok)-1 {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(tok[:i]))
	h, err2 := strconv.Atoi(strings.TrimSpace(tok[i+1:]))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

func parsePixelsMul(tok string) (int, int, bool) {
	for _, sep := range []string{"*", "×"} {
		if strings.Contains(tok, sep) {
			return parsePixels(strings.Replace(tok, sep, "x", 1))
		}
	}
	return 0, 0, false
}

// nearestRatio 按对数比例距离找最接近的比例。
func nearestRatio(w, h int) RatioDef {
	target := math.Log(float64(w) / float64(h))
	best := ratios[0]
	bestD := math.MaxFloat64
	for _, r := range ratios {
		d := math.Abs(math.Log(float64(r.W)/float64(r.H)) - target)
		if d < bestD {
			best, bestD = r, d
		}
	}
	return best
}

// resByArea 按像素面积吸附到 1K/2K/4K 档位。
// 实测锚点：1K·16:9 = 1344×756 ≈ 1.02MP；2K 约为其 2× 边长（≈4.1MP）；4K 再翻倍（≈16MP）。
func resByArea(area int) ResDef {
	switch {
	case area <= 2_400_000: // ≤ ~1.5K：1024² / 1344×756 / 1792×1024 都归 1K
		return mustRes(2)
	case area <= 12_000_000: // ~2K：2048² / 2688×1512 等
		return mustRes(3)
	default:
		return mustRes(5)
	}
}

func containsInt(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// ParseBackground 把 background/background_type 映射到 backgroundType（1 auto / 2 opaque / 3 transparent）。
// 返回 0 表示未指定（请求里不带该字段）。
func ParseBackground(raw string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "":
		return 0, nil
	case "auto", "1":
		return bgAuto, nil
	case "opaque", "keep", "保留背景", "2":
		return bgOpaque, nil
	case "transparent", "透明背景", "3":
		return bgTransparent, nil
	}
	return 0, fmt.Errorf("unsupported background %q (use auto | opaque | transparent)", raw)
}

// CheckCount 校验一次生成张数。n=0（未指定）→ 1，前提是该模型支持单张；
// 只支持多张的模型（如极致美学系列 supportGenerationLimits=[4]）不擅自放大张数（会多扣积分）→ 报错要求显式 n。
func CheckCount(n int, m *ModelDef) (int, error) {
	if n == 0 {
		if containsInt(m.Counts, 1) {
			return 1, nil
		}
		return 0, fmt.Errorf("n is required for %s: it does not support a single image (allowed: %s)", m.Name, joinInts(m.Counts))
	}
	if containsInt(m.Counts, n) {
		return n, nil
	}
	return 0, fmt.Errorf("n=%d is not supported by %s (allowed: %s)", n, m.Name, joinInts(m.Counts))
}

func joinInts(xs []int) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = strconv.Itoa(x)
	}
	return strings.Join(parts, ", ")
}

// ---- 画质档（imageQuality）----
//
// settings.imageQualities：1=low 低画质 · 2=medium 标准画质（前端默认）· 3=high 高画质 · 4=xhigh 超高画质 · 5=max 极致画质。
// 仅 supportImageQuality 非空的模型（fal-gpt-image-2-medium-quality / sky-gpt-image-2.5|2.6 flare|sunburst）接受该参数；
// 画布前端在模型支持时才下发 imageQuality（默认取模型 defaultImageQuality）。

var qualityNames = map[int]string{1: "low", 2: "medium", 3: "high", 4: "xhigh", 5: "max"}

// QualityName 返回 qualityID 的英文档位名（未知返回 ""）。
func QualityName(id int) string { return qualityNames[id] }

// ParseQuality 把 quality 参数映射到 imageQuality id；"" → 0（未指定）。
func ParseQuality(raw string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "":
		return 0, nil
	case "low", "1", "低", "低画质":
		return 1, nil
	case "medium", "standard", "2", "标准", "标准画质":
		return 2, nil
	case "high", "3", "高", "高画质":
		return 3, nil
	case "xhigh", "ultra", "4", "超高", "超高画质":
		return 4, nil
	case "max", "5", "极致", "极致画质":
		return 5, nil
	}
	return 0, fmt.Errorf("unsupported quality %q (use low | medium | high | xhigh | max, or 1-5)", raw)
}
