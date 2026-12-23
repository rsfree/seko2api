package main

// panel_state.go — 面板可写状态（data/panel_state.json，0600 原子写）。
//
// 对齐 miora2api 面板「账号运维 / 模型重定向」的可写能力：config.json 是只读挂载的
// 静态配置，面板运行期产生/修改的状态（面板添加的账号、禁用名单、模型重定向规则）
// 统一落到这个文件里，重启后恢复；不存在时视为空状态。
//
//	accounts       面板添加的账号（与 config 账号合并入池；同名的 config 账号优先）
//	disabled       被禁用的账号名（config 账号或面板账号；禁用 = 不参与轮询选号、不自动领登录积分）
//	model_redirect 模型重定向规则（有序，首条命中；from 支持 * 通配，to 必须是已知模型）

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ModelRedirectRule 是一条模型重定向规则：请求里的 model 名先按此表改写（先到先得）。
type ModelRedirectRule struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// PanelState 是 panel_state.json 的内容。
type PanelState struct {
	Accounts      []Account           `json:"accounts,omitempty"`
	Disabled      []string            `json:"disabled,omitempty"`
	ModelRedirect []ModelRedirectRule `json:"model_redirect,omitempty"`
}

const maxModelRedirectRules = 500

// panelStatePath 返回面板状态文件路径：与任务库同目录（容器里是挂载卷 /data）。
func panelStatePath(taskStorePath string) string {
	return filepath.Join(filepath.Dir(taskStorePath), "panel_state.json")
}

// panelStore 串行化面板状态的读改写；写入先落临时文件再 rename，跨重启恢复。
type panelStore struct {
	path string
	mu   sync.Mutex
	st   PanelState
}

// openPanelStore 读取面板状态文件；不存在 → 空状态（不主动创建，首次写入时落盘）。
func openPanelStore(path string) (*panelStore, error) {
	ps := &panelStore{path: path}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ps, nil
		}
		return nil, fmt.Errorf("read panel state %s: %w", path, err)
	}
	if err := json.Unmarshal(b, &ps.st); err != nil {
		return nil, fmt.Errorf("parse panel state %s: %w", path, err)
	}
	ps.st.ModelRedirect = normalizeModelRedirect(ps.st.ModelRedirect)
	return ps, nil
}

// snapshot 返回当前状态的深拷贝（调用方随便改，不影响内部）。
func (ps *panelStore) snapshot() PanelState {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return clonePanelState(ps.st)
}

// modelRedirectRules 返回当前生效的模型重定向规则拷贝（每次请求现读，热生效）。
func (ps *panelStore) modelRedirectRules() []ModelRedirectRule {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return append([]ModelRedirectRule(nil), ps.st.ModelRedirect...)
}

func clonePanelState(st PanelState) PanelState {
	out := PanelState{
		Accounts:      append([]Account(nil), st.Accounts...),
		Disabled:      append([]string(nil), st.Disabled...),
		ModelRedirect: append([]ModelRedirectRule(nil), st.ModelRedirect...),
	}
	return out
}

// update 在锁内基于当前状态的副本执行 fn；fn 成功且返回的副本与原状态不同才落盘。
// fn 返回错误 → 不落盘、不改内存状态（原错误返回）。
func (ps *panelStore) update(fn func(st *PanelState) error) (PanelState, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	next := clonePanelState(ps.st)
	if err := fn(&next); err != nil {
		return clonePanelState(ps.st), err
	}
	next.ModelRedirect = normalizeModelRedirect(next.ModelRedirect)
	next.Disabled = dedupeNonEmpty(next.Disabled)
	if err := ps.write(next); err != nil {
		return clonePanelState(ps.st), err
	}
	ps.st = next
	return clonePanelState(next), nil
}

// write 原子落盘（临时文件 + fsync + rename，0600）。调用方持锁。
func (ps *panelStore) write(st PanelState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(ps.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create panel state dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".panel_state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, ps.path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func dedupeNonEmpty(xs []string) []string {
	out := make([]string, 0, len(xs))
	seen := map[string]bool{}
	for _, x := range xs {
		x = strings.TrimSpace(x)
		if x == "" || seen[x] {
			continue
		}
		seen[x] = true
		out = append(out, x)
	}
	return out
}

// ---- 模型重定向（对齐 miora2api model_redirect：有序先到先得 / from 支持 * 通配 / to 必须具体模型） ----

// normalizeModelRedirect 归一化规则表：去空、去含 * 的 to、去 from==to 的无操作规则、
// 重复 from 先到先得、条数封顶。与 miora2api 的 normalize 语义一致。
func normalizeModelRedirect(rules []ModelRedirectRule) []ModelRedirectRule {
	out := make([]ModelRedirectRule, 0, len(rules))
	seen := map[string]bool{}
	for _, r := range rules {
		from := strings.TrimSpace(r.From)
		to := strings.TrimSpace(r.To)
		if from == "" || to == "" {
			continue
		}
		if strings.Contains(to, "*") {
			continue // 目标必须是具体模型名，不做通配展开
		}
		if strings.EqualFold(from, to) {
			continue // 无操作规则
		}
		key := strings.ToLower(from)
		if seen[key] {
			continue // 同 from 先到先得
		}
		seen[key] = true
		out = append(out, ModelRedirectRule{From: from, To: to})
		if len(out) >= maxModelRedirectRules {
			break
		}
	}
	return out
}

// validateModelRedirect 在归一化之后做业务校验：to 必须能解析到已知模型（含别名）。
func validateModelRedirect(rules []ModelRedirectRule) error {
	for _, r := range rules {
		if !knownModelName(r.To) {
			return fmt.Errorf("model_redirect %q → %q: target %q is not a known model (%s)", r.From, r.To, r.To, knownModelListString())
		}
	}
	return nil
}

// knownModelName 判断名字是否命中任一已知模型（图片 / 视频，含别名，大小写不敏感）。
func knownModelName(name string) bool {
	return FindModel(name) != nil || FindVideoModel(name) != nil
}

// knownModelListString 列出可用于重定向目标的模型主名。
func knownModelListString() string {
	names := make([]string, 0, len(Models)+len(VideoModels))
	for _, m := range Models {
		names = append(names, m.Name)
	}
	for _, m := range VideoModels {
		names = append(names, m.Name)
	}
	return strings.Join(names, ", ")
}

// applyModelRedirect 返回重定向后的模型名（首条命中即止，大小写不敏感）；无命中返回原名。
func applyModelRedirect(model string, rules []ModelRedirectRule) string {
	if model == "" || len(rules) == 0 {
		return model
	}
	low := strings.ToLower(model)
	for _, r := range rules {
		from := strings.ToLower(strings.TrimSpace(r.From))
		if from == "" {
			continue
		}
		if from == low || (strings.Contains(from, "*") && wildcardMatch(from, low)) {
			return r.To
		}
	}
	return model
}

// wildcardMatch 只支持 `*` 通配（匹配任意长度，可为空）的字面量匹配（两边都应是已小写的串）。
func wildcardMatch(pattern, s string) bool {
	if !strings.Contains(pattern, "*") {
		return pattern == s
	}
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, p := range parts[1 : len(parts)-1] {
		idx := strings.Index(s, p)
		if idx < 0 {
			return false
		}
		s = s[idx+len(p):]
	}
	if last == "" {
		return true
	}
	return len(s) >= len(last) && strings.HasSuffix(s, last)
}

// errAccountNotFound 用于账号管理 handler 的统一 404。
var errAccountNotFound = errors.New("account not found")
