package main

// crypto.go — Seko 网页端请求加密层的 Go 侧实现。
//
// Seko 的画布接口对「请求体」和「响应体」都做了混合加密：
//   - 每个请求：客户端随机生成一份密钥，把 JSON body 加密成 encrypted_body，密钥再被封装成
//     encrypted_key，随请求头 `encrypt-key` 一起发出；响应同样带 `encrypt-key` 头，客户端用它解密响应体。
//   - 站点把这套加解密编译成 wasm（/wasm/seko_wasm_<version>.js + _bg.wasm，导出 encrypt_req / decrypt_resp），
//     并带域名校验（非 *.sensetime.com 直接 ERR_DOMAIN_FORBIDDEN）。
//
// 这里不重写密码学：直接把官方 wasm 用 wazero 跑起来，用 Go 手写 wasm-bindgen 的 wbg 宿主胶水
// （对象堆 / Uint8Array / crypto.getRandomValues / window.location）。算法与站点完全一致，
// 站点换 wasm 版本时只需替换 assets 里的 .wasm 并核对导入表。
//
// 已验证：EncryptReq → 服务端 200 受理；DecryptResp → 与浏览器解密结果逐字节一致。

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync"
	"unicode/utf16"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

type jsKind int

const (
	kUndefined jsKind = iota
	kNull
	kBool
	kString
	kObject
	kU8Array // 自有字节数组（new Uint8Array(len)）
	kMemView // 指向 wasm 线性内存的视图（wasm slice → Uint8Array）
	kFunc
	kWindow // globalThis / window / self
	kLocation
	kCrypto
)

type jsVal struct {
	kind  jsKind
	b     bool
	str   string
	data  []byte // kU8Array 的底层数组
	off   int
	n     int
	mptr  uint32 // kMemView 起点
	name  string // kFunc 的名字（仅调试）
	props map[string]*jsVal
}

// WasmCrypto 持有官方 wasm 实例与 wasm-bindgen 侧的对象堆。
// 所有导出调用都在 mu 保护下串行执行（wasm 实例内部有可变状态）。
type WasmCrypto struct {
	mu sync.Mutex

	mod     api.Module
	mem     api.Memory
	malloc  api.Function // __wbindgen_export2 (size, align) -> ptr
	free    api.Function // __wbindgen_export4 (ptr, size, align)
	stackp  api.Function // __wbindgen_add_to_stack_pointer(delta) -> old
	encReq  api.Function // encrypt_req(retptr, ptr, len)
	decResp api.Function // decrypt_resp(retptr, p0, l0, p1, l1)

	heap     []*jsVal
	freeList []int32

	window   *jsVal
	location *jsVal
	crypto   *jsVal

	hostname string
	origin   string
}

// NewWasmCrypto 用官方 wasm 字节创建一个加密器。hostname / origin 必须通过 wasm 的域名校验。
func NewWasmCrypto(ctx context.Context, wasmBytes []byte, hostname, origin string) (*WasmCrypto, error) {
	s := &WasmCrypto{hostname: hostname, origin: origin}
	s.window = &jsVal{kind: kWindow, props: map[string]*jsVal{}}
	s.location = &jsVal{kind: kLocation}
	s.crypto = &jsVal{kind: kCrypto, props: map[string]*jsVal{}}

	// wasm-bindgen 对象堆前 132 个槽位是固定值：0..127 undefined（0 = None），
	// 128 undefined、129 null、130 true、131 false。
	s.heap = make([]*jsVal, 132)
	s.heap[128] = &jsVal{kind: kUndefined}
	s.heap[129] = &jsVal{kind: kNull}
	s.heap[130] = &jsVal{kind: kBool, b: true}
	s.heap[131] = &jsVal{kind: kBool, b: false}

	r := wazero.NewRuntime(ctx)
	b := r.NewHostModuleBuilder("wbg")
	add := func(name string, fn interface{}) { b.NewFunctionBuilder().WithFunc(fn).Export(name) }

	// ---- 位置/全局对象 ----
	add("__wbg_hostname_3c113d88be692391", func(arg0, arg1 int32) { s.passStringToWasm(arg0, s.hostname) })
	add("__wbg_origin_34fec44674212d17", func(arg0, arg1 int32) { s.passStringToWasm(arg0, s.origin) })
	add("__wbg_static_accessor_LOCATION_fec0b5ca1e5b44d7", func() int32 { return s.add(s.location) })
	add("__wbg_static_accessor_GLOBAL_769e6b65d6557335", func() int32 { return s.add(s.window) })
	add("__wbg_static_accessor_GLOBAL_THIS_60cf02db4de8e1c1", func() int32 { return s.add(s.window) })
	add("__wbg_static_accessor_WINDOW_a8924b26aa92d024", func() int32 { return s.add(s.window) })
	add("__wbg_static_accessor_SELF_08f5a74c69739274", func() int32 { return s.add(s.window) })

	// ---- 对象堆 / 类型判断 ----
	add("__wbindgen_object_drop_ref", func(i int32) { s.drop(i) })
	add("__wbindgen_object_clone_ref", func(i int32) int32 { return s.add(s.get(i)) })
	add("__wbg___wbindgen_is_string_704ef9c8fc131030", func(i int32) int32 { return s.isK(i, kString) })
	add("__wbg___wbindgen_is_function_8d400b8b1af978cd", func(i int32) int32 { return s.isK(i, kFunc) })
	add("__wbg___wbindgen_is_undefined_f6b95eab589e0269", func(i int32) int32 { return s.isK(i, kUndefined) })
	add("__wbg___wbindgen_is_object_ce774f3490692386", func(i int32) int32 {
		switch s.get(i).kind {
		case kObject, kU8Array, kMemView, kWindow, kLocation, kCrypto, kFunc:
			return 1
		}
		return 0
	})
	add("__wbg___wbindgen_throw_dd24417ed36fc46e", func(a0, a1 int32) {
		panic("wbg throw: " + s.readStr(a0, a1))
	})

	// ---- 随机数：crypto.getRandomValues(Uint8Array) → Go crypto/rand ----
	add("__wbg_crypto_574e78ad8b13b65f", func(i int32) int32 { return s.add(s.crypto) })
	add("__wbg_msCrypto_a61aeb35a24c1329", func(i int32) int32 { return s.add(&jsVal{kind: kUndefined}) })
	add("__wbg_getRandomValues_b8f5dbd5f3995a9e", func(a0, a1 int32) { s.getRandomValues(a1) })
	add("__wbg_randomFillSync_ac0988aba3254290", func(a0, a1 int32) { s.getRandomValues(a1) })
	// Node 环境探测用的属性：一律 undefined，让 getrandom 走浏览器 WebCrypto 分支。
	add("__wbg_process_dc0fbacc7c1c06f7", func(i int32) int32 { return s.add(&jsVal{kind: kUndefined}) })
	add("__wbg_versions_c01dfd4722a88165", func(i int32) int32 { return s.add(&jsVal{kind: kUndefined}) })
	add("__wbg_node_905d3e251edff8a2", func(i int32) int32 { return s.add(&jsVal{kind: kUndefined}) })
	add("__wbg_require_60cc747a6bc5215a", func() int32 { return s.add(&jsVal{kind: kUndefined}) })

	// ---- Uint8Array / 对象 / 函数 ----
	add("__wbg_new_with_length_aa5eaf41d35235e5", func(n int32) int32 {
		return s.add(&jsVal{kind: kU8Array, data: make([]byte, n), n: int(n)})
	})
	add("__wbg_length_22ac23eaec9d8053", func(a0 int32) int32 { return s.lengthOf(a0) })
	add("__wbg_subarray_845f2f5bce7d061a", func(a0, a1, a2 int32) int32 { return s.subarray(a0, uint32(a1), uint32(a2)) })
	// Uint8Array.prototype.set.call(wasmMemSlice, jsArray)：把 jsArray 拷进 wasm 内存切片
	add("__wbg_prototypesetcall_dfe9b766cdc1f1fd", func(a0, a1, a2 int32) { s.typedArraySet(a0, a1, a2) })
	add("__wbg_new_1ba21ce319a06297", func() int32 { return s.add(&jsVal{kind: kObject, props: map[string]*jsVal{}}) })
	add("__wbg_set_3f1d0b984ed272ed", func(a0, a1, a2 int32) {
		o := s.get(a0)
		k := s.take(a1)
		v := s.take(a2)
		if o.props == nil {
			o.props = map[string]*jsVal{}
		}
		o.props[k.str] = v
	})
	add("__wbg_new_no_args_cb138f77cf6151ee", func(a0, a1 int32) int32 {
		return s.add(&jsVal{kind: kFunc, name: s.readStr(a0, a1)})
	})
	add("__wbg_call_3020136f7a2d6e44", func(a0, a1, a2 int32) int32 {
		s.logf("unexpected __wbg_call(3) on %q", s.get(a0).name)
		return s.add(&jsVal{kind: kUndefined})
	})
	add("__wbg_call_abb4ff46ce38be40", func(a0, a1 int32) int32 {
		s.logf("unexpected __wbg_call(2) on %q", s.get(a0).name)
		return s.add(&jsVal{kind: kUndefined})
	})
	add("__wbindgen_cast_cb9088102bce6b30", func(ptr, n int32) int32 {
		return s.add(&jsVal{kind: kMemView, mptr: uint32(ptr), n: int(n)})
	})
	add("__wbindgen_cast_2241b6af4c4b2941", func(ptr, n int32) int32 {
		return s.add(&jsVal{kind: kString, str: s.readStr(ptr, n)})
	})

	if _, err := b.Instantiate(ctx); err != nil {
		return nil, fmt.Errorf("instantiate wbg host module: %w", err)
	}
	mod, err := r.InstantiateWithConfig(ctx, wasmBytes, wazero.NewModuleConfig().WithStartFunctions())
	if err != nil {
		return nil, fmt.Errorf("instantiate seko wasm: %w", err)
	}
	s.mod = mod
	s.mem = mod.Memory()
	s.malloc = mod.ExportedFunction("__wbindgen_export2")
	s.free = mod.ExportedFunction("__wbindgen_export4")
	s.stackp = mod.ExportedFunction("__wbindgen_add_to_stack_pointer")
	s.encReq = mod.ExportedFunction("encrypt_req")
	s.decResp = mod.ExportedFunction("decrypt_resp")
	if s.mem == nil || s.malloc == nil || s.stackp == nil || s.encReq == nil || s.decResp == nil {
		return nil, fmt.Errorf("seko wasm missing expected exports (wasm version changed?)")
	}
	return s, nil
}

func (s *WasmCrypto) logf(format string, a ...any) {
	// 只在排障时打开：wasm 走到未建模的 JS 调用时留痕
	_ = format
	_ = a
}

// ---- 对象堆 ----

func (s *WasmCrypto) add(v *jsVal) int32 {
	if v == nil {
		v = &jsVal{kind: kUndefined}
	}
	if n := len(s.freeList); n > 0 {
		idx := s.freeList[n-1]
		s.freeList = s.freeList[:n-1]
		s.heap[idx] = v
		return idx
	}
	s.heap = append(s.heap, v)
	return int32(len(s.heap) - 1)
}

func (s *WasmCrypto) get(i int32) *jsVal {
	if i <= 0 || int(i) >= len(s.heap) || s.heap[i] == nil {
		return &jsVal{kind: kUndefined}
	}
	return s.heap[i]
}

func (s *WasmCrypto) take(i int32) *jsVal {
	v := s.get(i)
	s.drop(i)
	return v
}

func (s *WasmCrypto) drop(i int32) {
	if i < 132 || int(i) >= len(s.heap) {
		return
	}
	if s.heap[i] == nil {
		return
	}
	s.heap[i] = nil
	s.freeList = append(s.freeList, i)
}

func (s *WasmCrypto) isK(i int32, k jsKind) int32 {
	if s.get(i).kind == k {
		return 1
	}
	return 0
}

// ---- 内存 / 字符串 ----

func (s *WasmCrypto) readStr(ptr, n int32) string {
	b, ok := s.mem.Read(uint32(ptr), uint32(n))
	if !ok {
		return ""
	}
	return string(b)
}

// passStringToWasm 复刻 glue 的 passStringToWasm0：malloc(len) 后写入，并把 (ptr,len) 写到 arg0 指向的返回槽。
func (s *WasmCrypto) passStringToWasm(arg0 int32, str string) {
	ctx := context.Background()
	rp, err := s.malloc.Call(ctx, uint64(len(str)), 1)
	if err != nil {
		panic("seko wasm malloc: " + err.Error())
	}
	p := uint32(rp[0])
	if len(str) > 0 {
		s.mem.Write(p, []byte(str))
	}
	s.mem.WriteUint32Le(uint32(arg0), p)
	s.mem.WriteUint32Le(uint32(arg0)+4, uint32(len(str)))
}

func (s *WasmCrypto) lengthOf(a0 int32) int32 {
	v := s.get(a0)
	switch v.kind {
	case kU8Array, kMemView:
		return int32(v.n)
	case kString:
		return int32(len(utf16.Encode([]rune(v.str))))
	}
	return 0
}

func (s *WasmCrypto) subarray(a0 int32, start, end uint32) int32 {
	v := s.get(a0)
	n := uint32(v.n)
	if start > n {
		start = n
	}
	if end > n {
		end = n
	}
	if end < start {
		end = start
	}
	if v.kind == kMemView {
		return s.add(&jsVal{kind: kMemView, mptr: v.mptr + start, n: int(end - start)})
	}
	return s.add(&jsVal{kind: kU8Array, data: v.data, off: v.off + int(start), n: int(end - start)})
}

func (s *WasmCrypto) bytesOf(v *jsVal) []byte {
	if v.kind == kMemView {
		b, _ := s.mem.Read(v.mptr, uint32(v.n))
		return b
	}
	if v.off+v.n > len(v.data) {
		return nil
	}
	return v.data[v.off : v.off+v.n]
}

func (s *WasmCrypto) getRandomValues(view int32) {
	v := s.get(view)
	buf := make([]byte, v.n)
	if _, err := rand.Read(buf); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	copy(s.bytesOf(v), buf)
}

// typedArraySet 对应 glue 的：
//
//	Uint8Array.prototype.set.call(getArrayU8FromWasm0(arg0, arg1), getObject(arg2))
//
// 即 dst 是 wasm 内存切片 [arg0, arg0+arg1)，src 是 JS 侧 Uint8Array(arg2)。
func (s *WasmCrypto) typedArraySet(memPtr, memLen, src int32) {
	t := s.get(src)
	n := int(memLen)
	if t.n < n {
		n = t.n
	}
	b := s.bytesOf(t)
	if n > 0 && len(b) >= n {
		s.mem.Write(uint32(memPtr), b[:n])
	}
}

// ---- 导出 API ----

func (s *WasmCrypto) writeArg(ctx context.Context, str string) (uint32, uint32, error) {
	rp, err := s.malloc.Call(ctx, uint64(len(str)), 1)
	if err != nil {
		return 0, 0, err
	}
	p := uint32(rp[0])
	if len(str) > 0 {
		if !s.mem.Write(p, []byte(str)) {
			return 0, 0, fmt.Errorf("wasm memory write failed")
		}
	}
	return p, uint32(len(str)), nil
}

// Encrypt 加密请求体。返回 (encrypted_body, encrypted_key)。
// encrypted_body 作为请求体、encrypted_key 作为请求头 `encrypt-key` 的值。
func (s *WasmCrypto) Encrypt(body string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()

	rp, err := s.stackp.Call(ctx, ^uint64(15)) // -16
	if err != nil {
		return "", "", err
	}
	retptr := uint32(rp[0])
	ptr, n, err := s.writeArg(ctx, body)
	if err != nil {
		s.stackp.Call(ctx, 16)
		return "", "", err
	}
	if _, err := s.encReq.Call(ctx, uint64(retptr), uint64(ptr), uint64(n)); err != nil {
		s.stackp.Call(ctx, 16)
		return "", "", fmt.Errorf("wasm encrypt_req trapped: %w", err)
	}
	r0, _ := s.mem.ReadUint32Le(retptr)
	r1, _ := s.mem.ReadUint32Le(retptr + 4)
	r2, _ := s.mem.ReadUint32Le(retptr + 8)
	s.stackp.Call(ctx, 16)
	if r2 != 0 {
		e := s.take(int32(r1))
		return "", "", fmt.Errorf("encrypt_req failed: %s", jsErrText(e))
	}
	obj := s.take(int32(r0))
	if obj == nil || obj.props == nil {
		return "", "", fmt.Errorf("encrypt_req returned no object")
	}
	eb := obj.props["encrypted_body"]
	ek := obj.props["encrypted_key"]
	if eb == nil || ek == nil {
		return "", "", fmt.Errorf("encrypt_req result missing fields")
	}
	return eb.str, ek.str, nil
}

// Decrypt 解密响应体。encBody 为响应原文，encKey 为响应头 `encrypt-key`。
func (s *WasmCrypto) Decrypt(encBody, encKey string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()

	rp, err := s.stackp.Call(ctx, ^uint64(15))
	if err != nil {
		return "", err
	}
	retptr := uint32(rp[0])
	p0, l0, err := s.writeArg(ctx, encBody)
	if err != nil {
		s.stackp.Call(ctx, 16)
		return "", err
	}
	p1, l1, err := s.writeArg(ctx, encKey)
	if err != nil {
		s.stackp.Call(ctx, 16)
		return "", err
	}
	if _, err := s.decResp.Call(ctx, uint64(retptr), uint64(p0), uint64(l0), uint64(p1), uint64(l1)); err != nil {
		s.stackp.Call(ctx, 16)
		return "", fmt.Errorf("wasm decrypt_resp trapped: %w", err)
	}
	r0, _ := s.mem.ReadUint32Le(retptr)
	r1, _ := s.mem.ReadUint32Le(retptr + 4)
	r2, _ := s.mem.ReadUint32Le(retptr + 8)
	r3, _ := s.mem.ReadUint32Le(retptr + 12)
	if r3 != 0 {
		s.stackp.Call(ctx, 16)
		e := s.take(int32(r2))
		return "", fmt.Errorf("decrypt_resp failed: %s", jsErrText(e))
	}
	out := s.readStr(int32(r0), int32(r1))
	if s.free != nil && r0 != 0 {
		s.free.Call(ctx, uint64(r0), uint64(r1), 1)
	}
	s.stackp.Call(ctx, 16)
	return out, nil
}

func jsErrText(e *jsVal) string {
	if e == nil {
		return "unknown"
	}
	if e.str != "" {
		return e.str
	}
	if e.props != nil {
		for _, k := range []string{"message", "name"} {
			if v, ok := e.props[k]; ok && v.str != "" {
				return v.str
			}
		}
	}
	return "wasm error"
}

var _ = binary.LittleEndian // keep import used if build tags trim helpers
