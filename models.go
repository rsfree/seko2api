package main

// models.go — 模型注册表 + size 语义映射（纯函数，无网络/无全局状态）。
//
// 取值全部来自对 seko.sensetime.com 的实测（stories/settings 解密结果 + 画布节点底栏报价）：
//   visionRatios:        9:16=2, 16:9=1, 3:4=4, 4:3=3, 21:9=5, 1:1=6
//   imageResolutions:    2=1K, 3=2K, 4=3K, 5=4K（NB3 只支持 2/3/5）
//   imageBackgroundTypes: 1=auto, 2=opaque(保留背景), 3=transparent(透明背景)
//   sky-nano-banana-3:   默认 1K；支持 1K/2K/4K；maxReferenceCount 14；count ∈ {1,2,4}
//                        原价 1K=4 / 2K=5 / 4K=10 积分；促销「限时25折」1K=1 / 2K=2 / 4K=4
//                        促销窗口 2026-12-14 20:00:00 ~ 2026-12-22 23:59:59（UTC+8）

import (
	"fmt"
	"math"
	"sort"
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
	Name        string   // 对外主名，例如 seko-nb3
	Aliases     []string // 别名（大小写不敏感）
	Upstream    string   // 站点模型 code，例如 sky-nano-banana-3
	DisplayName string
	Family      string // "image"（为后续视频模型留位）
	RatioIDs    []int
	ResTypes    []int // 支持的 resolutionType
	Counts      []int // 支持的一次生成张数
	PromptMin   int
	PromptMax   int
	MaxRefs     int
	// 促销价与目录原价（按 resolutionType 索引）
	PromoPoints map[int]int
	Points      map[int]int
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

// PointsFor 返回当前生效的单张积分消耗（促销期内用促销价）。
func (m *ModelDef) PointsFor(resType int) int {
	if p, ok := m.PromoPoints[resType]; ok && time.Now().Before(promoEndAt) {
		return p
	}
	if p, ok := m.Points[resType]; ok {
		return p
	}
	return 0
}

// Models 是服务对外暴露的模型列表（顺序即 /v1/models 顺序）。
var Models = []*ModelDef{
	{
		Name:        "seko-nb3",
		Aliases:     []string{"nb3", "nb-3", "nano-banana-3", "sky-nano-banana-3", "nb3-1k", "全能图片 NB 3"},
		Upstream:    "sky-nano-banana-3",
		DisplayName: "全能图片 NB 3",
		Family:      "image",
		RatioIDs:    []int{1, 2, 3, 4, 5, 6},
		ResTypes:    []int{2, 3, 5},
		Counts:      []int{1, 2, 4},
		PromptMin:   3,
		PromptMax:   5000,
		MaxRefs:     14,
		PromoPoints: map[int]int{2: 1, 3: 2, 5: 4},
		Points:      map[int]int{2: 4, 3: 5, 5: 10},
	},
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
//	""             → 默认 1:1 · 1K（native）
//	"1K"/"2K"/"4K" → 档位；比例取 1:1
//	"16:9"         → 比例；档位取 1K
//	"2K|16:9"      → 档位 + 比例
//	"1024x1024"    → 像素 → 取最接近的比例 + 按面积吸附档位
func ParseSize(raw string, m *ModelDef) (SizePlan, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return SizePlan{Ratio: mustRatio(6), Res: mustRes(2), Applied: "native"}, nil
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
		// 像素 WxH
		if w, h, ok := parsePixels(tok); ok {
			r := nearestRatio(w, h)
			plan.Ratio, haveRatio = r, true
			plan.Res, haveRes = resByArea(w*h), true
			plan.Pixels, plan.WantW, plan.WantH = true, w, h
			continue
		}
		// "1024*1024" / "1024×768"
		if w, h, ok := parsePixelsMul(tok); ok {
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
		plan.Res = mustRes(2) // 只给了比例 → 1K
	}
	// 模型能力检查
	if !containsInt(m.RatioIDs, plan.Ratio.ID) {
		return plan, fmt.Errorf("ratio %s not supported by %s", plan.Ratio.Name, m.Name)
	}
	if !containsInt(m.ResTypes, plan.Res.Type) {
		return plan, fmt.Errorf("resolution %s not supported by %s (supported: 1K, 2K, 4K)", plan.Res.Name, m.Name)
	}
	if plan.Pixels {
		plan.Applied = "ratio_only" // 像素只被吸附到比例+档位；是否 exact 由实际尺寸决定
	} else {
		plan.Applied = "ratio_only"
	}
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

// CheckCount 校验一次生成张数（只允许 1 / 2 / 4）。
func CheckCount(n int, m *ModelDef) (int, error) {
	if n == 0 {
		return 1, nil
	}
	if containsInt(m.Counts, n) {
		return n, nil
	}
	sort.Ints(m.Counts)
	return 0, fmt.Errorf("n=%d is not supported by %s (allowed: %s)", n, m.Name, joinInts(m.Counts))
}

func joinInts(xs []int) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = strconv.Itoa(x)
	}
	return strings.Join(parts, ", ")
}
