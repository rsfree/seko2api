package main

// image_models_test.go — 图片模型全表（image_models.go）与 per-model 能力/价格/参数校验的零计费测试。
//
// 覆盖：注册表完整性（字段 / 能力 / 价格覆盖 / 名字与别名唯一）/ ParseSize 模型默认档位与拒绝 /
// CheckCount 仅支持多张的模型 / ParseQuality 与 PointsFor（画质二级价表、NB3 历史促销过期）/
// HTTP 层：quality、background、image、n、ratio、resolution 的 400 与正常 200 路径（fakeSeko，零上游调用）。

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// imageModelByName 在注册表里按对外主名精确找模型（测试用；找不到直接 Fatal）。
func imageModelByName(t *testing.T, name string) *ModelDef {
	t.Helper()
	for _, m := range Models {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("model %q not in Models", name)
	return nil
}

func TestImageModelRegistryIntegrity(t *testing.T) {
	if len(Models) != 32 {
		t.Fatalf("Models count = %d, want 32 (settings.imageModels)", len(Models))
	}
	if Models[0].Name != "seko-nb3" || Models[0].Upstream != "sky-nano-banana-3" {
		t.Fatalf("Models[0] = %s/%s, want seko-nb3/sky-nano-banana-3", Models[0].Name, Models[0].Upstream)
	}
	// 名字 & 别名全局唯一（大小写不敏感）：FindModel 按顺序首命中，重名会让某个模型永远不可达
	seen := map[string]string{}
	claim := func(key, owner string) {
		if prev, dup := seen[key]; dup && prev != owner {
			t.Fatalf("model identifier %q claimed by both %s and %s", key, prev, owner)
		}
		seen[key] = owner
	}
	standard, gptQuality, youchuan := 0, 0, 0
	for _, m := range Models {
		if m.Name == "" || m.Upstream == "" || m.DisplayName == "" || m.Family != "image" {
			t.Fatalf("model %+v missing identity fields", m)
		}
		claim(strings.ToLower(m.Name), m.Name)
		claim(strings.ToLower(m.Upstream), m.Name)
		for _, a := range m.Aliases {
			if strings.TrimSpace(a) == "" {
				t.Fatalf("model %s has empty alias", m.Name)
			}
			claim(strings.ToLower(a), m.Name)
		}
		if len(m.RatioIDs) == 0 || len(m.ResTypes) == 0 || len(m.Counts) == 0 {
			t.Fatalf("model %s has empty capability set: ratios=%v res=%v counts=%v", m.Name, m.RatioIDs, m.ResTypes, m.Counts)
		}
		for _, id := range m.RatioIDs {
			if _, ok := ratioByID(id); !ok {
				t.Fatalf("model %s unknown ratio id %d", m.Name, id)
			}
		}
		for _, rt := range m.ResTypes {
			if _, ok := resByType(rt); !ok {
				t.Fatalf("model %s unknown resolution type %d", m.Name, rt)
			}
			// 每个支持档位都必须有价（默认画质下 > 0），否则积分闸与预估会是 0
			if p := m.PointsFor(rt, 0); p <= 0 {
				t.Fatalf("model %s resolution %d has no price (PointsFor=0)", m.Name, rt)
			}
		}
		if !containsInt(m.ResTypes, m.DefaultResType) {
			t.Fatalf("model %s default resolution %d not in ResTypes %v", m.Name, m.DefaultResType, m.ResTypes)
		}
		if m.PromptMin <= 0 || m.PromptMax <= m.PromptMin {
			t.Fatalf("model %s prompt limits unexpected: %d..%d", m.Name, m.PromptMin, m.PromptMax)
		}
		if m.MaxRefs < 0 || m.MaxRefs > 16 {
			t.Fatalf("model %s max refs unexpected: %d", m.Name, m.MaxRefs)
		}
		if len(m.Backgrounds) > 0 {
			if m.DefaultBg == 0 || !containsInt(m.Backgrounds, m.DefaultBg) {
				t.Fatalf("model %s default bg %d not in %v", m.Name, m.DefaultBg, m.Backgrounds)
			}
			for _, bg := range m.Backgrounds {
				if bg < bgAuto || bg > bgTransparent {
					t.Fatalf("model %s unknown background %d", m.Name, bg)
				}
			}
		}
		if len(m.Qualities) > 0 {
			if m.DefaultQuality == 0 || !containsInt(m.Qualities, m.DefaultQuality) {
				t.Fatalf("model %s default quality %d not in %v", m.Name, m.DefaultQuality, m.Qualities)
			}
			for _, q := range m.Qualities {
				if QualityName(q) == "" {
					t.Fatalf("model %s unknown quality id %d", m.Name, q)
				}
				for _, rt := range m.ResTypes {
					if p := m.PointsFor(rt, q); p <= 0 {
						t.Fatalf("model %s res %d quality %d has no price", m.Name, rt, q)
					}
				}
			}
		} else if m.DefaultQuality != 0 || len(m.QualityPoints) != 0 {
			t.Fatalf("model %s has quality data without Qualities", m.Name)
		}
		if m.Standard {
			standard++
		}
		if m.SupportsQuality() {
			gptQuality++
		}
		if m.MaxRefs == 0 {
			youchuan++
		}
	}
	if standard != 29 {
		t.Fatalf("standard models = %d, want 29 (32 minus 3 square-grid)", standard)
	}
	if gptQuality != 5 {
		// fal-gpt-image-2-medium-quality + sky-gpt-image-2.5/2.6 flare/sunburst
		t.Fatalf("quality-capable models = %d, want 5", gptQuality)
	}
	if youchuan != 6 {
		t.Fatalf("no-reference models = %d, want 6", youchuan)
	}

	// FindModel：主名 / 上游 code / 别名 / 大小写不敏感
	for in, want := range map[string]string{
		"seko-nb3":                   "seko-nb3",
		"SKY-NANO-BANANA-3":          "seko-nb3",
		"nb3":                        "seko-nb3",
		"sky-gpt-image-2.6-flare":    "sky-gpt-image-2.6-flare",
		"Sky-GPT-Image-2.6-Sunburst": "sky-gpt-image-2.6-sunburst",
		"g2.6-pro":                   "sky-gpt-image-2.6-sunburst",
		"auto":                       "seko-auto",
		"seko-auto":                  "seko-auto",
		"智能选择":                       "seko-auto",
		"z-image":                    "z-image",
		"qwen-image-3.0":             "qwen-image-3.0",
		"kling-image-4-0":            "kling-image-4-0",
		"MiniMax-H3-image-highspeed": "MiniMax-H3-image-highspeed",
		"ali-youchuan-niji7":         "ali-youchuan-niji7",
		"seko_idx":                   "seko_idx",
		"wan2.7-image-pro":           "wan2.7-image-pro",
		"volc_seedream_v55":          "volc_seedream_v55",
		"fal-gpt-image-2-medium-quality-square-grid": "fal-gpt-image-2-medium-quality-square-grid",
	} {
		m := FindModel(in)
		if m == nil || m.Name != want {
			t.Fatalf("FindModel(%q) = %v, want %s", in, m, want)
		}
	}
	if FindModel("seko-video") != nil || FindModel("gpt-image-9") != nil {
		t.Fatal("unknown image model must not resolve")
	}
	// 视频模型不在图片注册表里
	if FindVideoModel("seko-nb3") != nil {
		t.Fatal("image model must not resolve as video model")
	}
}

func TestParseSizeModelDefaults(t *testing.T) {
	// 默认 2K 的模型（fal-gpt-image-2-medium-quality defaultResolutionType=3）
	fg := imageModelByName(t, "fal-gpt-image-2-medium-quality")
	for _, c := range []struct {
		in      string
		ratioID int
		resType int
		applied string
	}{
		{"", 6, 3, "native"},         // 默认 1:1 · 模型默认档位 2K
		{"16:9", 1, 3, "ratio_only"}, // 只给比例 → 模型默认档位
		{"2K", 6, 3, "ratio_only"},
		{"1K", 6, 2, "ratio_only"},
		{"16:9|4K", 1, 5, "ratio_only"},
	} {
		got, err := ParseSize(c.in, fg)
		if err != nil {
			t.Fatalf("ParseSize(%q, fal-gpt-image-2-medium-quality): %v", c.in, err)
		}
		if got.Ratio.ID != c.ratioID || got.Res.Type != c.resType || got.Applied != c.applied {
			t.Fatalf("ParseSize(%q) = ratio %d res %d applied %q, want %d/%d/%q", c.in, got.Ratio.ID, got.Res.Type, got.Applied, c.ratioID, c.resType, c.applied)
		}
	}

	// 只支持 2K/4K 的模型："" 落到 2K；显式 1K → 报错并列出支持的档位
	u16 := imageModelByName(t, "sensenova-u1.6-lite")
	if got, err := ParseSize("", u16); err != nil || got.Res.Type != 3 || got.Ratio.ID != 6 {
		t.Fatalf("ParseSize(\"\", u1.6-lite) = %+v, %v; want 1:1/2K", got, err)
	}
	if _, err := ParseSize("1K", u16); err == nil || !strings.Contains(err.Error(), "supported: 2K, 4K") {
		t.Fatalf("ParseSize(1K, u1.6-lite) err = %v, want supported: 2K, 4K", err)
	}

	// 不支持 21:9 的模型（z-image：aspectRatioList 无 5）
	zi := imageModelByName(t, "z-image")
	if _, err := ParseSize("21:9", zi); err == nil || !strings.Contains(err.Error(), "ratio 21:9 not supported by z-image") {
		t.Fatalf("ParseSize(21:9, z-image) err = %v", err)
	}
	if got, err := ParseSize("1:1", zi); err != nil || got.Res.Type != 2 {
		t.Fatalf("ParseSize(1:1, z-image) = %+v, %v", got, err)
	}

	// NB3 默认行为不变（"" → 1:1 1K；3K 仍不支持）
	nb3 := FindModel("seko-nb3")
	if got, err := ParseSize("", nb3); err != nil || got.Ratio.ID != 6 || got.Res.Type != 2 || got.Applied != "native" {
		t.Fatalf("ParseSize(\"\", nb3) = %+v, %v", got, err)
	}
	// 3K 不在站点的 imageResolutions（只有 1K/2K/4K 三档）→ token 级不支持
	if _, err := ParseSize("3K", nb3); err == nil || !strings.Contains(err.Error(), "unsupported size token") {
		t.Fatalf("ParseSize(3K, nb3) err = %v", err)
	}

	// 像素写法遇到不支持的档位 → 显式报错（不偷偷换档）
	if _, err := ParseSize("1024x1024", u16); err == nil || !strings.Contains(err.Error(), "resolution 1K not supported") {
		t.Fatalf("ParseSize(1024x1024, u1.6-lite) err = %v", err)
	}
}

func TestCheckCountPerModel(t *testing.T) {
	// 极致美学系列 supportGenerationLimits=[4]：未指定 n 不擅自放大成 4 张（会多扣 4 倍积分）
	yc := imageModelByName(t, "ali-youchuan-v82")
	if _, err := CheckCount(0, yc); err == nil || !strings.Contains(err.Error(), "n is required for ali-youchuan-v82") {
		t.Fatalf("CheckCount(0, youchuan) err = %v", err)
	}
	if _, err := CheckCount(1, yc); err == nil || !strings.Contains(err.Error(), "allowed: 4") {
		t.Fatalf("CheckCount(1, youchuan) err = %v", err)
	}
	if n, err := CheckCount(4, yc); err != nil || n != 4 {
		t.Fatalf("CheckCount(4, youchuan) = %d, %v", n, err)
	}
	// 常规模型：n=0 → 1；n=3 → 报错
	qw := imageModelByName(t, "qwen-image-3.0")
	if n, err := CheckCount(0, qw); err != nil || n != 1 {
		t.Fatalf("CheckCount(0, qwen) = %d, %v", n, err)
	}
	if _, err := CheckCount(3, qw); err == nil || !strings.Contains(err.Error(), "allowed: 1, 2, 4") {
		t.Fatalf("CheckCount(3, qwen) err = %v", err)
	}
}

func TestParseQualityAndPricing(t *testing.T) {
	good := map[string]int{"": 0, "low": 1, "1": 1, "低画质": 1, "medium": 2, "standard": 2, "2": 2, "标准画质": 2, "HIGH": 3, "3": 3, "xhigh": 4, "ultra": 4, "4": 4, "max": 5, "5": 5, "极致画质": 5}
	for in, want := range good {
		got, err := ParseQuality(in)
		if err != nil || got != want {
			t.Errorf("ParseQuality(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"rainbow", "6", "0", "-1", "ultra-max"} {
		if _, err := ParseQuality(bad); err == nil {
			t.Errorf("ParseQuality(%q): expected error", bad)
		}
	}

	// NB3：无画质档、有背景档；历史促销已过期 → 现价 = 原价 4/5/10
	nb3 := FindModel("seko-nb3")
	if nb3.SupportsQuality() || !nb3.SupportsBackground() {
		t.Fatalf("nb3 capabilities: quality=%v bg=%v", nb3.SupportsQuality(), nb3.SupportsBackground())
	}
	if nb3.EffectiveQuality(0) != 0 || nb3.EffectiveQuality(3) != 0 {
		t.Fatal("non-quality model must not emit imageQuality")
	}
	for rt, want := range map[int]int{2: 4, 3: 5, 5: 10} {
		if got := nb3.PointsFor(rt, 0); got != want {
			t.Fatalf("nb3 PointsFor(%d) = %d, want %d", rt, got, want)
		}
		if got := nb3.PointsFor(rt, 3); got != want {
			t.Fatalf("nb3 PointsFor(%d, quality=3) = %d, want %d (quality ignored)", rt, got, want)
		}
	}

	// G2.6 Fast：画质 1..5；默认 medium(2)；1K/medium=4、1K/low=2、1K/high=13、4K/max=45
	fl := FindModel("sky-gpt-image-2.6-flare")
	if !fl.SupportsQuality() || len(fl.Qualities) != 5 || !containsInt(fl.Backgrounds, bgTransparent) {
		t.Fatalf("flare capabilities unexpected: %+v", fl)
	}
	if fl.EffectiveQuality(0) != 2 || fl.EffectiveQuality(5) != 5 || fl.EffectiveQuality(1) != 1 {
		t.Fatal("flare EffectiveQuality unexpected")
	}
	for _, c := range []struct{ rt, q, want int }{
		{2, 0, 4}, {2, 2, 4}, {2, 1, 2}, {2, 3, 13}, {2, 4, 16}, {2, 5, 22},
		{3, 2, 5}, {3, 3, 16}, {5, 2, 10}, {5, 5, 45},
	} {
		if got := fl.PointsFor(c.rt, c.q); got != c.want {
			t.Fatalf("flare PointsFor(res=%d, quality=%d) = %d, want %d", c.rt, c.q, got, c.want)
		}
	}

	// 全能图片 G2：只有 3 档画质（low/medium/high），无 xhigh/max
	g2 := FindModel("fal-gpt-image-2-medium-quality")
	if g2.SupportsQuality() != true || len(g2.Qualities) != 3 || g2.DefaultQuality != 2 {
		t.Fatalf("g2 quality caps unexpected: %+v", g2.Qualities)
	}
	for _, c := range []struct{ rt, q, want int }{{2, 1, 2}, {2, 2, 4}, {2, 3, 13}, {5, 3, 32}, {3, 0, 5}} {
		if got := g2.PointsFor(c.rt, c.q); got != c.want {
			t.Fatalf("g2 PointsFor(res=%d, quality=%d) = %d, want %d", c.rt, c.q, got, c.want)
		}
	}

	// 仅 1K 的便宜模型 & 无参考图 / 无背景 / 无画质
	zi := FindModel("z-image")
	if zi.PointsFor(2, 0) != 1 || zi.SupportsBackground() || zi.SupportsQuality() || zi.MaxRefs != 0 {
		t.Fatalf("z-image caps unexpected: %+v", zi)
	}
	// 自动选择：1K=1、2K 走 deductPoints 兜底=1
	au := FindModel("seko-auto")
	if au == nil || au.PointsFor(2, 0) != 1 || au.PointsFor(3, 0) != 1 || au.MaxRefs != 3 || containsInt(au.RatioIDs, 5) {
		t.Fatalf("seko-auto caps unexpected: %+v", au)
	}
}

// ---- HTTP 层（fakeSeko，零真实调用）----

func TestImagesModelValidationZeroCost(t *testing.T) {
	f := newFakeSeko(t)
	f.setPoints(100, 0)
	f.setDetailWithPoints("GENERATING_COMPLETED", "https://example.invalid/out.jpg", 1.0, 1)
	svc := newPanelSvc(t, f)

	bad := []struct{ body, want string }{
		// background：不支持背景档的模型显式 400
		{`{"model":"z-image","prompt":"a red apple","background":"transparent"}`, "background is not supported by z-image"},
		// quality：不支持画质档的模型显式 400
		{`{"model":"z-image","prompt":"a red apple","quality":"high"}`, "quality is not supported by z-image"},
		{`{"model":"qwen-image-3.0","prompt":"a red apple","quality":"1"}`, "quality is not supported by qwen-image-3.0"},
		// quality 写法非法 / 档位超出该模型支持范围
		{`{"model":"sky-gpt-image-2.6-flare","prompt":"a red apple","quality":"rainbow"}`, "unsupported quality"},
		{`{"model":"fal-gpt-image-2-medium-quality","prompt":"a red apple","quality":"max"}`, "is not supported by fal-gpt-image-2-medium-quality (supported: low, medium, high)"},
		// 参考图：maxReferenceCount=0 的模型不接受 image
		{`{"model":"z-image","prompt":"a red apple","image":"data:image/jpeg;base64,/9j/4AAQ"}`, "reference images (image field) are not supported by z-image"},
		// 张数：极致美学系列只支持 n=4
		{`{"model":"ali-youchuan-v82","prompt":"a red apple"}`, "n is required for ali-youchuan-v82"},
		{`{"model":"ali-youchuan-v82","prompt":"a red apple","n":1}`, "n=1 is not supported by ali-youchuan-v82 (allowed: 4)"},
		// 比例：z-image 不支持 21:9
		{`{"model":"z-image","prompt":"a red apple","size":"21:9"}`, "ratio 21:9 not supported by z-image"},
		// 档位：u1.6-lite 只支持 2K/4K
		{`{"model":"sensenova-u1.6-lite","prompt":"a red apple","size":"1K"}`, "resolution 1K not supported by sensenova-u1.6-lite (supported: 2K, 4K)"},
		// prompt 长度按模型：z-image max 800
		{`{"model":"z-image","prompt":"` + strings.Repeat("长", 801) + `"}`, "prompt is too long (max 800 characters)"},
	}
	for _, c := range bad {
		rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", c.body, panelTestKeyA, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("body %s\n => %d %s\n want 400 containing %q", c.body, rec.Code, rec.Body.String(), c.want)
		}
	}
	if n := f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node/gen-image"); n != 0 {
		t.Fatalf("invalid requests reached upstream gen-image: %d", n)
	}

	// 正常路径：三种代表模型（非 NB3 便宜模型 / 画质模型指定 quality / auto 别名）
	good := []struct {
		body      string
		wantModel string
	}{
		{`{"model":"z-image","prompt":"a red apple on a table"}`, "z-image"},
		{`{"model":"sky-gpt-image-2.6-flare","prompt":"a red apple on a table","size":"1K","quality":"low"}`, "sky-gpt-image-2.6-flare"},
		{`{"model":"auto","prompt":"a red apple on a table"}`, "auto"},
		{`{"model":"fal-gpt-image-2-medium-quality","prompt":"a red apple on a table","quality":"high","size":"2K|16:9"}`, "fal-gpt-image-2-medium-quality"},
		{`{"model":"sky-gpt-image-2.6-sunburst","prompt":"a red apple on a table","size":"16:9","background":"transparent","quality":"max"}`, "sky-gpt-image-2.6-sunburst"},
	}
	for _, c := range good {
		rec := arkDo(t, svc, http.MethodPost, "/v1/images/generations", c.body, panelTestKeyA, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("body %s => %d %s", c.body, rec.Code, rec.Body.String())
			continue
		}
		var resp imageGenResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Model != c.wantModel {
			t.Errorf("resp.Model = %q, want %q", resp.Model, c.wantModel)
		}
	}
	if n := f.callCount(http.MethodPost, "/seko-api/seko-canvas/v1/canvas-node/gen-image"); n != len(good) {
		t.Fatalf("gen-image calls = %d, want %d", n, len(good))
	}

	// /v1/models：32 个图片模型 + 1 个视频模型
	rec := arkDo(t, svc, http.MethodGet, "/v1/models", "", panelTestKeyA, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models = %d", rec.Code)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	ids := map[string]bool{}
	for _, m := range list.Data {
		ids[m.ID] = true
	}
	if len(list.Data) != len(Models)+len(VideoModels) {
		t.Fatalf("/v1/models count = %d, want %d", len(list.Data), len(Models)+len(VideoModels))
	}
	for _, want := range []string{"seko-nb3", "seko-auto", "z-image", "sky-gpt-image-2.6-flare", "qwen-image-3.0", "kling-image-4-0", "seko-video-2.0"} {
		if !ids[want] {
			t.Errorf("/v1/models missing %q", want)
		}
	}
}

func TestPanelModelsViewAllImageModels(t *testing.T) {
	svc := newPanelSvc(t, newFakeSeko(t))
	pm := buildPanelModels()
	if len(pm.Image) != len(Models) {
		t.Fatalf("panel image models = %d, want %d", len(pm.Image), len(Models))
	}
	byName := map[string]panelImageModel{}
	for _, m := range pm.Image {
		byName[m.Name] = m
	}
	nb3 := byName["seko-nb3"]
	if len(nb3.Resolutions) != 3 || nb3.DefaultResolution != "1K" || len(nb3.Backgrounds) != 3 ||
		strings.Join(nb3.Backgrounds, ",") != "auto,opaque,transparent" || len(nb3.Qualities) != 0 || len(nb3.Prices) != 3 {
		t.Fatalf("panel nb3 view unexpected: %+v", nb3)
	}
	fl := byName["sky-gpt-image-2.6-flare"]
	if len(fl.Qualities) != 5 || fl.DefaultQuality != "medium" || len(fl.Prices) != 15 || !fl.Standard {
		t.Fatalf("panel flare view unexpected: qualities=%v default=%q prices=%d standard=%v", fl.Qualities, fl.DefaultQuality, len(fl.Prices), fl.Standard)
	}
	// 价格行：1K × low = 2、1K × medium = 4、1K × high = 13
	want := map[string]int{"1K|low": 2, "1K|medium": 4, "1K|high": 13, "4K|max": 45}
	for _, p := range fl.Prices {
		key := p.Res + "|" + p.Quality
		if w, ok := want[key]; ok {
			if p.CurrentPoints != w || p.ListPoints != w {
				t.Errorf("flare price %s = %+v, want %d", key, p, w)
			}
			delete(want, key)
		}
	}
	if len(want) != 0 {
		t.Errorf("flare missing price rows: %v", want)
	}
	// 极致美学 V8.2：标准生图=true，但只支持 n=4、无参考图、无背景/画质
	yc := byName["ali-youchuan-v82"]
	if !yc.Standard || yc.MaxRefs != 0 || len(yc.Backgrounds) != 0 || len(yc.Qualities) != 0 || len(yc.Counts) != 1 || yc.Counts[0] != 4 {
		t.Fatalf("panel youchuan view unexpected: %+v", yc)
	}
	// 多格/短剧专用模型：Standard=false
	if sq := byName["q2-pro-square-grid"]; sq.Standard {
		t.Fatalf("square-grid model must not be Standard: %+v", sq)
	}
	// /v1/stats 里的模型列表同样完整（panel JSON 序列化路径）
	rec := panelGet(t, svc, "/v1/stats")
	var st panelStats
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if len(st.Models.Image) != len(Models) {
		t.Fatalf("stats models.image = %d, want %d", len(st.Models.Image), len(Models))
	}
	if st.Models.Image[1].Name != "seko-auto" || !st.Models.Image[1].Standard {
		t.Fatalf("stats models.image[1] = %+v", st.Models.Image[1])
	}
}
