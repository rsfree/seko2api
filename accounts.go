package main

// accounts.go — 账号注册表（config 账号 + 面板添加的账号）+ 轮询选号。
//
// 账号池是动态的：启动时从 config.Accounts（来源 config）与 panel_state.json 的 accounts
// （来源 panel）装配；运行期通过面板「添加账号 / 禁用 / 启用 / 删除」变更（见 panel_accounts.go）。
// 禁用 = 不参与轮询选号、不自动领取登录积分（余额查询 / 面板展示仍可看）。
//
// 并发模型：entries 切片不可变（写时复制整体替换），读路径（list/byName/pick）只持读锁；
// 这样 pick 返回的 *Account 是值拷贝，调用方随便用，不会与并发的启停/增删互相踩。

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	acctSourceConfig = "config"
	acctSourcePanel  = "panel"

	// maxAccounts 账号池上限（config + panel），防止面板被灌爆。
	maxAccounts = 64
)

// acctNameRe 账号名规则：字母/数字开头，允许字母数字 _ - .，最长 32 字符。
var acctNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,31}$`)

// acctEntry 是注册表里的一个账号（不可变，变更时整体替换条目）。
type acctEntry struct {
	Acc      Account
	Sem      chan struct{} // 每账号并发闸（容量 = max_concurrent_per_account）
	Disabled bool
	Source   string // acctSourceConfig | acctSourcePanel
}

// acctRegistry 是并发安全的账号表。
type acctRegistry struct {
	mu      sync.RWMutex
	entries []*acctEntry
	rr      atomic.Uint64
}

func newAcctRegistry() *acctRegistry { return &acctRegistry{} }

// list 返回当前账号条目的快照（切片拷贝，条目不可变）。
func (r *acctRegistry) list() []*acctEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*acctEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

func (r *acctRegistry) count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.entries)
}

// enabledCount 返回未禁用账号数。
func (r *acctRegistry) enabledCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, e := range r.entries {
		if !e.Disabled {
			n++
		}
	}
	return n
}

// byName 按名称查账号条目（找不到返回 nil）。
func (r *acctRegistry) byName(name string) *acctEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, e := range r.entries {
		if e.Acc.Name == name {
			return e
		}
	}
	return nil
}

// set 整体替换（启动装配用）。
func (r *acctRegistry) set(entries []*acctEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append([]*acctEntry(nil), entries...)
}

// add 追加一个账号；重名或超过上限报错。
func (r *acctRegistry) add(e *acctEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) >= maxAccounts {
		return fmt.Errorf("account pool is full (limit %d)", maxAccounts)
	}
	for _, cur := range r.entries {
		if cur.Acc.Name == e.Acc.Name {
			return fmt.Errorf("account %q already exists", e.Acc.Name)
		}
	}
	next := make([]*acctEntry, 0, len(r.entries)+1)
	next = append(next, r.entries...)
	next = append(next, e)
	r.entries = next
	return nil
}

// remove 按名称移除；返回是否找到。
func (r *acctRegistry) remove(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := -1
	for i, e := range r.entries {
		if e.Acc.Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	next := make([]*acctEntry, 0, len(r.entries)-1)
	next = append(next, r.entries[:idx]...)
	next = append(next, r.entries[idx+1:]...)
	r.entries = next
	return true
}

// setDisabled 启停账号（写时复制替换对应条目）；返回是否找到。
func (r *acctRegistry) setDisabled(name string, disabled bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := -1
	for i, e := range r.entries {
		if e.Acc.Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	if r.entries[idx].Disabled == disabled {
		return true
	}
	cp := *r.entries[idx]
	cp.Disabled = disabled
	next := make([]*acctEntry, len(r.entries))
	copy(next, r.entries)
	next[idx] = &cp
	r.entries = next
	return true
}

// pick 轮询选号：从上次位置继续找下一个未禁用账号，返回账号拷贝与其并发闸。
// 全部账号都被禁用（或池为空）→ (nil, nil)。
func (r *acctRegistry) pick() (*Account, chan struct{}) {
	entries := r.list()
	n := len(entries)
	if n == 0 {
		return nil, nil
	}
	for i := 0; i < n; i++ {
		idx := int((r.rr.Add(1) - 1) % uint64(n))
		e := entries[idx]
		if e.Disabled {
			continue
		}
		acc := e.Acc
		return &acc, e.Sem
	}
	return nil, nil
}

// newAcctEntry 构造账号条目（并发闸容量 = limit，至少 1）。
func newAcctEntry(acc Account, disabled bool, source string, limit int) *acctEntry {
	if limit <= 0 {
		limit = 1
	}
	return &acctEntry{Acc: acc, Sem: make(chan struct{}, limit), Disabled: disabled, Source: source}
}

// initAccounts 用 config 账号 + 面板状态装配注册表：
//   - config 账号在前（来源 config）；disabled 名单命中即禁用；
//   - 面板账号追加在后（来源 panel）；与 config 账号重名的面板账号跳过（config 优先）。
func initAccounts(cfgAccounts []Account, st PanelState, limit int, logf func(format string, args ...any)) *acctRegistry {
	reg := newAcctRegistry()
	disabled := make(map[string]bool, len(st.Disabled))
	for _, n := range st.Disabled {
		disabled[n] = true
	}
	entries := make([]*acctEntry, 0, len(cfgAccounts)+len(st.Accounts))
	seen := make(map[string]bool, len(cfgAccounts)+len(st.Accounts))
	for _, a := range cfgAccounts {
		seen[a.Name] = true
		entries = append(entries, newAcctEntry(a, disabled[a.Name], acctSourceConfig, limit))
	}
	for _, a := range st.Accounts {
		if seen[a.Name] {
			if logf != nil {
				logf("panel account %q conflicts with a config account; config account wins", a.Name)
			}
			continue
		}
		if len(entries) >= maxAccounts {
			if logf != nil {
				logf("panel account %q skipped: account pool is full (limit %d)", a.Name, maxAccounts)
			}
			continue
		}
		seen[a.Name] = true
		entries = append(entries, newAcctEntry(a, disabled[a.Name], acctSourcePanel, limit))
	}
	reg.set(entries)
	return reg
}

// normalizeAccountName 规范化账号名：去空白；空则回落到 fallback（通常是 user_id）。
func normalizeAccountName(name, fallback string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = strings.TrimSpace(fallback)
	}
	return name
}
