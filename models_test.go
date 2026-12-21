package main

import (
	"testing"
)

func TestParseSize(t *testing.T) {
	nb3 := FindModel("seko-nb3")
	if nb3 == nil {
		t.Fatal("seko-nb3 model must exist")
	}
	cases := []struct {
		in        string
		ratioID   int
		resType   int
		applied   string
		pixels    bool
		wantW     int
		wantH     int
		expectErr bool
	}{
		{"", 6, 2, "native", false, 0, 0, false},       // 默认 1:1 · 1K
		{"1K", 6, 2, "ratio_only", false, 0, 0, false}, // 档位 → 1:1
		{"2K", 6, 3, "ratio_only", false, 0, 0, false},
		{"4k", 6, 5, "ratio_only", false, 0, 0, false}, // 大小写不敏感
		{"3K", 0, 0, "", false, 0, 0, true},            // NB3 不支持 3K
		{"16:9", 1, 2, "ratio_only", false, 0, 0, false},
		{"9:16", 2, 2, "ratio_only", false, 0, 0, false},
		{"3:4", 4, 2, "ratio_only", false, 0, 0, false},
		{"4:3", 3, 2, "ratio_only", false, 0, 0, false},
		{"21:9", 5, 2, "ratio_only", false, 0, 0, false},
		{"1:1", 6, 2, "ratio_only", false, 0, 0, false},
		{"2K|16:9", 1, 3, "ratio_only", false, 0, 0, false},
		{"16:9 4K", 1, 5, "ratio_only", false, 0, 0, false},
		{"1024x1024", 6, 2, "ratio_only", true, 1024, 1024, false},
		{"1344x756", 1, 2, "ratio_only", true, 1344, 756, false},
		{"2688x1512", 1, 3, "ratio_only", true, 2688, 1512, false},
		{"1024*1024", 6, 2, "ratio_only", true, 1024, 1024, false},
		{"1024×1024", 6, 2, "ratio_only", true, 1024, 1024, false},
		{"1792x1024", 1, 2, "ratio_only", true, 1792, 1024, false}, // 7:4 → 最近 16:9
		{"bogus", 0, 0, "", false, 0, 0, true},
		{"0x0", 0, 0, "", false, 0, 0, true},
	}
	for _, c := range cases {
		got, err := ParseSize(c.in, nb3)
		if c.expectErr {
			if err == nil {
				t.Errorf("ParseSize(%q): expected error, got %+v", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseSize(%q): unexpected error %v", c.in, err)
			continue
		}
		if got.Ratio.ID != c.ratioID || got.Res.Type != c.resType || got.Applied != c.applied || got.Pixels != c.pixels || got.WantW != c.wantW || got.WantH != c.wantH {
			t.Errorf("ParseSize(%q) = ratio %d res %d applied %q pixels %v %dx%d; want ratio %d res %d applied %q pixels %v %dx%d",
				c.in, got.Ratio.ID, got.Res.Type, got.Applied, got.Pixels, got.WantW, got.WantH,
				c.ratioID, c.resType, c.applied, c.pixels, c.wantW, c.wantH)
		}
	}
}

func TestCheckCount(t *testing.T) {
	nb3 := FindModel("nb3")
	if nb3 == nil {
		t.Fatal("alias nb3 must resolve")
	}
	for _, n := range []int{0, 1, 2, 4} {
		if _, err := CheckCount(n, nb3); err != nil {
			t.Errorf("CheckCount(%d) unexpected err: %v", n, err)
		}
	}
	if got, _ := CheckCount(0, nb3); got != 1 {
		t.Errorf("CheckCount(0) = %d, want 1", got)
	}
	for _, n := range []int{-1, 3, 5, 8} {
		if _, err := CheckCount(n, nb3); err == nil {
			t.Errorf("CheckCount(%d): expected error", n)
		}
	}
}

func TestParseBackground(t *testing.T) {
	good := map[string]int{"": 0, "auto": 1, "opaque": 2, "keep": 2, "transparent": 3, "1": 1, "2": 2, "3": 3}
	for in, want := range good {
		got, err := ParseBackground(in)
		if err != nil || got != want {
			t.Errorf("ParseBackground(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := ParseBackground("rainbow"); err == nil {
		t.Error("ParseBackground(rainbow): expected error")
	}
}

func TestModelAliasesAndPoints(t *testing.T) {
	for _, name := range []string{"seko-nb3", "SEKO-NB3", "nb3", "nano-banana-3", "sky-nano-banana-3"} {
		m := FindModel(name)
		if m == nil || m.Upstream != "sky-nano-banana-3" {
			t.Errorf("FindModel(%q) = %v", name, m)
		}
	}
	if FindModel("seko-video") != nil {
		t.Error("unknown model must not resolve")
	}
	m := FindModel("seko-nb3")
	// 促销期内：1K=1 / 2K=2 / 4K=4；原价：4/5/10
	if promoEndAt.Unix() != 1797955199 { // 2026-12-22 23:59:59 +08
		t.Errorf("promoEndAt = %d", promoEndAt.Unix())
	}
	if got := m.Points[2]; got != 4 {
		t.Errorf("list price 1K = %d, want 4", got)
	}
	if got := m.Points[5]; got != 10 {
		t.Errorf("list price 4K = %d, want 10", got)
	}
}
