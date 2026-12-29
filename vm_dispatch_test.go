package lua

import (
	"context"
	"math"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"
)

type extNaNValue float64

func (e extNaNValue) String() string   { return "extnan" }
func (e extNaNValue) Type() LValueType { return LTUserData }

type countingCancelContext struct {
	context.Context
	cancel     context.CancelFunc
	cancelOn   int32
	errCalls   int32
	onErrCheck func(call int32)
}

func (c *countingCancelContext) Err() error {
	n := atomic.AddInt32(&c.errCalls, 1)
	if c.onErrCheck != nil {
		c.onErrCheck(n)
	}
	if c.cancelOn > 0 && n >= c.cancelOn {
		c.cancel()
	}
	return c.Context.Err()
}

func protoHasOpcode(p *FunctionProto, op int) bool {
	for _, inst := range p.Code {
		if opGetOpCode(inst) == op {
			return true
		}
	}
	for _, sub := range p.FunctionPrototypes {
		if protoHasOpcode(sub, op) {
			return true
		}
	}
	return false
}

func TestMetatableSentinelAndGlobalEnvBounds(t *testing.T) {
	origLoop := MaxTableGetLoop
	defer func() { MaxTableGetLoop = origLoop }()

	holder := &struct {
		X   LNilType
		Pad int
	}{}
	distinctNil := &holder.X
	var typedNil *LNilType

	L := NewState()
	defer L.Close()

	fn, err := L.LoadString(`local t = ...; t[1] = 3; return t[1]`)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		mt        LValue
		expectErr bool
		expectVal LNumber
	}{
		{name: "standard_LNil", mt: LNil, expectErr: false, expectVal: 3},
		{name: "distinct_LNilType_ptr", mt: distinctNil, expectErr: true, expectVal: 8},
		{name: "typed_nil_LNilType", mt: typedNil, expectErr: true, expectVal: 8},
		{name: "go_nil_interface", mt: nil, expectErr: true, expectVal: 8},
		{name: "empty_table_mt", mt: L.NewTable(), expectErr: true, expectVal: 8},
		{name: "non_table_LValue_mt", mt: LString("mt"), expectErr: true, expectVal: 8},
	}

	for _, tc := range cases {
		tb := L.NewTable()
		tb.RawSetInt(1, LNumber(8))
		tb.Metatable = tc.mt

		MaxTableGetLoop = 0
		L.Push(fn)
		L.Push(tb)
		callErr := L.PCall(1, 1, nil)
		MaxTableGetLoop = origLoop

		if tc.expectErr {
			if callErr == nil {
				t.Fatalf("%s: expected error under MaxTableGetLoop=0, got nil", tc.name)
			}
			if !strings.Contains(callErr.Error(), "too many recursions in settable") {
				t.Fatalf("%s: unexpected error: %v", tc.name, callErr)
			}
			if got := tb.RawGetInt(1); got != tc.expectVal {
				t.Fatalf("%s: table[1] mutated to %v, want %v", tc.name, got, tc.expectVal)
			}
		} else {
			if callErr != nil {
				t.Fatalf("%s: unexpected error: %v", tc.name, callErr)
			}
			got := L.ToNumber(-1)
			L.Pop(1)
			if got != tc.expectVal {
				t.Fatalf("%s: got %v, want %v", tc.name, got, tc.expectVal)
			}
		}
	}

	// Verify Dictionary vs Shape global environment write parity under MaxTableGetLoop=0
	// when the environment has an empty metatable (no __newindex).
	dictEnv := L.NewTable()
	dictEnv.RawSet(LFalse, LTrue) // force Dictionary mode
	dictEnv.RawSetString("x", LNumber(1))
	L.SetMetatable(dictEnv, L.NewTable())
	if dictEnv.record != nil {
		t.Fatalf("expected Dictionary environment")
	}

	if err := L.DoString(`local t = { x = 1 }; _shape_env = t`); err != nil {
		t.Fatal(err)
	}
	shapeEnv := L.GetGlobal("_shape_env").(*LTable)
	L.SetMetatable(shapeEnv, L.NewTable())
	if shapeEnv.record == nil {
		t.Fatalf("expected Shape environment")
	}

	writeFn, err := L.LoadString(`x = 42`)
	if err != nil {
		t.Fatal(err)
	}

	dictFn := L.NewFunctionFromProto(writeFn.Proto)
	dictFn.Env = dictEnv
	MaxTableGetLoop = 0
	L.Push(dictFn)
	dictErr := L.PCall(0, 0, nil)
	MaxTableGetLoop = origLoop
	if dictErr == nil || !strings.Contains(dictErr.Error(), "too many recursions in settable") {
		t.Fatalf("dict env under MaxTableGetLoop=0: expected settable recursion error, got %v", dictErr)
	}
	if got := dictEnv.RawGetString("x"); got != LNumber(1) {
		t.Fatalf("dict env x = %v, want 1", got)
	}

	shapeFn := L.NewFunctionFromProto(writeFn.Proto)
	shapeFn.Env = shapeEnv
	MaxTableGetLoop = 0
	L.Push(shapeFn)
	shapeErr := L.PCall(0, 0, nil)
	MaxTableGetLoop = origLoop
	if shapeErr != nil {
		t.Fatalf("shape env under MaxTableGetLoop=0: unexpected error %v", shapeErr)
	}
	if got := shapeEnv.RawGetString("x"); got != LNumber(42) {
		t.Fatalf("shape env x = %v, want 42", got)
	}
}

func TestSparseIntGetTableIBounds(t *testing.T) {
	origLoop := MaxTableGetLoop
	defer func() { MaxTableGetLoop = origLoop }()

	L := NewState()
	defer L.Close()

	fn255, err := L.LoadString(`local t = ...; return t[255]`)
	if err != nil {
		t.Fatal(err)
	}
	fn254, err := L.LoadString(`local t = ...; return t[254]`)
	if err != nil {
		t.Fatal(err)
	}
	if !protoHasOpcode(fn255.Proto, OP_GETTABLEI) || !protoHasOpcode(fn254.Proto, OP_GETTABLEI) {
		t.Fatalf("expected OP_GETTABLEI in compiled bytecode")
	}

	tb := L.NewTable()
	tb.RawSetInt(255, LNumber(42))
	if tb.arrayLen() != 0 || tb.intHashCount != 1 {
		t.Fatalf("expected sparse int table (array=%d, intHashCount=%d)", tb.arrayLen(), tb.intHashCount)
	}

	for _, tc := range []struct {
		name string
		fn   *LFunction
		want LValue
	}{
		{"present_sparse_255", fn255, LNumber(42)},
		{"absent_sparse_254", fn254, LNil},
	} {
		MaxTableGetLoop = 0
		L.Push(tc.fn)
		L.Push(tb)
		err0 := L.PCall(1, 1, nil)
		MaxTableGetLoop = origLoop
		if err0 == nil || !strings.Contains(err0.Error(), "too many recursions in gettable") {
			t.Fatalf("%s under MaxTableGetLoop=0: got err=%v, want recursion error", tc.name, err0)
		}

		L.Push(tc.fn)
		L.Push(tb)
		if err1 := L.PCall(1, 1, nil); err1 != nil {
			t.Fatalf("%s under default MaxTableGetLoop: unexpected err=%v", tc.name, err1)
		}
		got := L.Get(-1)
		L.Pop(1)
		if got != tc.want {
			t.Fatalf("%s under default MaxTableGetLoop: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestContextBudgetPerEntryAndDebugLine(t *testing.T) {
	L := NewState()
	defer L.Close()

	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cctx := &countingCancelContext{
		Context:  baseCtx,
		cancel:   cancel,
		cancelOn: 3,
	}
	L.SetContext(cctx)

	fn, err := L.LoadString(`
		for i = 1, 70 do end
		flag = 1
	`)
	if err != nil {
		t.Fatal(err)
	}

	for run := 1; run <= 2; run++ {
		L.SetGlobal("flag", LNumber(0))
		L.Push(fn)
		if err := L.PCall(0, 0, nil); err != nil {
			t.Fatalf("run %d: unexpected cancellation error %v (errCalls=%d)", run, err, atomic.LoadInt32(&cctx.errCalls))
		}
		if got := L.GetGlobal("flag"); got != LNumber(1) {
			t.Fatalf("run %d: flag = %v, want 1", run, got)
		}
	}
	if got := atomic.LoadInt32(&cctx.errCalls); got != 2 {
		t.Fatalf("errCalls = %d, want 2 (fresh per-entry 128-tick budget)", got)
	}

	// RemoveContext + re-attach + nested PCall + negative JMP & FORLOOP cancellation lines.
	L.RemoveContext()
	L.Push(fn)
	if err := L.PCall(0, 0, nil); err != nil {
		t.Fatalf("after RemoveContext: unexpected error %v", err)
	}

	// Verify bare global lookup/store, numeric OP_POW, and no-meta OP_LEN do not
	// prematurely sync cf.Pc observable from Context.Err() via GetInfo.
	scripts := []struct {
		name    string
		src     string
		wantOp  int
		wantVal LValue
	}{
		{"bare_getglobal_miss", "local x = missing_global\nfor i = 1, 128 do end\nreturn x", OP_GETGLOBAL, LNil},
		{"bare_setglobal", "g_bare_set = 123\nfor i = 1, 128 do end\nreturn g_bare_set", OP_SETGLOBAL, LNumber(123)},
		{"numeric_pow", "local y = 2\nlocal x = y ^ 3\nfor i = 1, 128 do end\nreturn x", OP_POW, LNumber(8)},
		{"nometa_len", "local t = {1, 2, 3}\nlocal n = #t\nfor i = 1, 128 do end\nreturn n", OP_LEN, LNumber(3)},
	}
	for _, sc := range scripts {
		L2 := NewState()
		fn2, err := L2.LoadString(sc.src)
		if err != nil {
			L2.Close()
			t.Fatalf("%s: load error: %v", sc.name, err)
		}
		if !protoHasOpcode(fn2.Proto, sc.wantOp) {
			L2.Close()
			t.Fatalf("%s: expected opcode %d in compiled proto", sc.name, sc.wantOp)
		}
		var observedLine int
		var observedCalls int32
		ctx2, cancel2 := context.WithCancel(context.Background())
		cctx2 := &countingCancelContext{
			Context: ctx2,
			cancel:  cancel2,
			onErrCheck: func(call int32) {
				if call == 2 { // first tick inside mainLoop (call 1 is entry check)
					if dbg, ok := L2.GetStack(0); ok {
						_, _ = L2.GetInfo("l", dbg, LNil)
						observedLine = dbg.CurrentLine
						observedCalls++
					}
				}
			},
		}
		L2.SetContext(cctx2)
		L2.Push(fn2)
		if err := L2.PCall(0, 1, nil); err != nil {
			L2.Close()
			t.Fatalf("%s: unexpected error: %v", sc.name, err)
		}
		gotVal := L2.Get(-1)
		L2.Pop(1)
		L2.Close()
		if gotVal != sc.wantVal {
			t.Fatalf("%s: got %v, want %v", sc.name, gotVal, sc.wantVal)
		}
		if observedCalls != 1 {
			t.Fatalf("%s: expected 1 loop-tick Err() observation, got %d", sc.name, observedCalls)
		}
		if observedLine != -1 {
			t.Fatalf("%s: observedLine = %d, want -1 (cf.Pc must not sync prematurely)", sc.name, observedLine)
		}
	}

	// Verify real zero-distance OP_JMP (sbx == 0) following OP_TFORLOOP still ticks
	// the context check counter on every successful iteration.
	tforCases := []struct {
		iters     int
		wantCalls int32
	}{
		{127, 1},
		{128, 2},
		{129, 2},
		{255, 2},
		{256, 3},
	}
	for _, tc := range tforCases {
		L3 := NewState()
		if err := L3.DoString(`local t = {}; for i = 1, 300 do t[i] = i end; iter_fn, iter_tbl, iter_init = ipairs(t)`); err != nil {
			L3.Close()
			t.Fatal(err)
		}
		code := make([]uint32, 0, tc.iters*2+1)
		for i := 0; i < tc.iters; i++ {
			code = append(code, opCreateABC(OP_TFORLOOP, 0, 0, 1))
			code = append(code, opCreateASbx(OP_JMP, 0, 0))
		}
		code = append(code, opCreateABC(OP_RETURN, 3, 2, 0))
		p := &FunctionProto{
			SourceName:         "synthetic_tfor_zero_jmp",
			NumParameters:      3,
			NumUsedRegisters:   6,
			Code:               code,
			DbgSourcePositions: make([]int, len(code)),
		}
		p.ensureConstCache()
		fn3 := L3.NewFunctionFromProto(p)

		ctx3, cancel3 := context.WithCancel(context.Background())
		cctx3 := &countingCancelContext{Context: ctx3, cancel: cancel3}
		L3.SetContext(cctx3)
		L3.Push(fn3)
		L3.Push(L3.GetGlobal("iter_fn"))
		L3.Push(L3.GetGlobal("iter_tbl"))
		L3.Push(L3.GetGlobal("iter_init"))
		if err := L3.PCall(3, 1, nil); err != nil {
			L3.Close()
			t.Fatalf("tfor zero-jmp (%d iters): unexpected error: %v", tc.iters, err)
		}
		got := L3.ToNumber(-1)
		L3.Pop(1)
		L3.Close()
		if got != LNumber(tc.iters) {
			t.Fatalf("tfor zero-jmp (%d iters): got %v, want %d", tc.iters, got, tc.iters)
		}
		if calls := atomic.LoadInt32(&cctx3.errCalls); calls != tc.wantCalls {
			t.Fatalf("tfor zero-jmp (%d iters): errCalls = %d, want %d", tc.iters, calls, tc.wantCalls)
		}
	}
}

func TestContextErrReentryRegistryAndStackGrowth(t *testing.T) {
	// 1. Direct balanced registry growth triggered inside Context.Err().
	regCases := []struct {
		name string
		src  string
		want LNumber
	}{
		{"pow", "local a = {1, 2, 3}\nfor i = 1, 128 do end\nlocal x = 10\nprobe = x ^ 2\nreturn probe", 100},
		{"getglobal_miss", "local a = {1, 2, 3}\nfor i = 1, 128 do end\nlocal x = 20\nlocal y = missing_reentry_global\nprobe = x\nreturn probe", 20},
		{"len", "local a = {1, 2, 3}\nfor i = 1, 128 do end\nlocal x = 42\nlocal y = #a\nprobe = x + y\nreturn probe", 45},
		{"newtable", "local a = {1, 2, 3}\nfor i = 1, 128 do end\nlocal t = {}\nt[1] = 3\nprobe = t[1]\nreturn probe", 3},
		{"setglobal", "local a = {1, 2, 3}\nfor i = 1, 128 do end\nlocal x = 42\nprobe = x\nreturn probe", 42},
	}
	for _, tc := range regCases {
		L := NewState(Options{
			RegistrySize:     128,
			RegistryMaxSize:  4096,
			RegistryGrowStep: 128,
		})
		grew := false
		ctx, cancel := context.WithCancel(context.Background())
		cctx := &countingCancelContext{
			Context: ctx,
			cancel:  cancel,
			onErrCheck: func(call int32) {
				if call == 2 {
					old := L.GetTop()
					L.SetTop(old + 256)
					L.SetTop(old)
					grew = len(L.reg.array) > 128
				}
			},
		}
		L.SetContext(cctx)
		if err := L.DoString(tc.src); err != nil {
			L.Close()
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		got := L.ToNumber(-1)
		L.Pop(1)
		L.Close()
		if !grew {
			t.Fatalf("%s: expected registry growth inside Context.Err()", tc.name)
		}
		if got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// 2. Recursive __index metamethod triggered via L.GetField inside Context.Err().
	{
		L := NewState(Options{
			RegistrySize:     128,
			RegistryMaxSize:  4096,
			RegistryGrowStep: 128,
		})
		if err := L.DoString(`
			local function deepen(n)
				local a, b, c, d, e, f, g, h = n, n+1, n+2, n+3, n+4, n+5, n+6, n+7
				if n <= 0 then return a end
				return deepen(n - 1) + b - a
			end
			watcher = setmetatable({}, {
				__index = function()
					return deepen(24)
				end
			})
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		watcher := L.GetGlobal("watcher")
		inHook := false
		grew := false
		ctx, cancel := context.WithCancel(context.Background())
		cctx := &countingCancelContext{
			Context: ctx,
			cancel:  cancel,
			onErrCheck: func(call int32) {
				if call == 2 && !inHook {
					inHook = true
					_ = L.GetField(watcher, "dummy")
					grew = len(L.reg.array) > 128
					inHook = false
				}
			},
		}
		L.SetContext(cctx)
		if err := L.DoString("local a = {1, 2, 3}\nfor i = 1, 128 do end\nlocal x = 10\nprobe = x ^ 2\nreturn probe"); err != nil {
			L.Close()
			t.Fatalf("metamethod reentry: unexpected error: %v", err)
		}
		got := L.ToNumber(-1)
		L.Pop(1)
		L.Close()
		if !grew {
			t.Fatalf("metamethod reentry: expected registry growth > 128")
		}
		if got != 100 {
			t.Fatalf("metamethod reentry: got %v, want 100", got)
		}
	}

	// 3. Call-stack relocation under MinimizeStackMemory=true inside Context.Err():
	// both cancellation line accuracy and safe continuation without cancellation.
	for _, shouldCancel := range []bool{true, false} {
		L := NewState(Options{
			RegistrySize:        128,
			RegistryMaxSize:     4096,
			RegistryGrowStep:    128,
			CallStackSize:       64,
			MinimizeStackMemory: true,
		})
		var peakStack int
		L.SetGlobal("record_stack_peak", L.NewFunction(func(L *LState) int {
			if len(L.stack.array) > peakStack {
				peakStack = len(L.stack.array)
			}
			return 0
		}))
		if err := L.DoString(`
			function grow_stack(n)
				if n <= 0 then
					record_stack_peak()
					return 1
				end
				return grow_stack(n - 1) + 1
			end
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		growFn := L.GetGlobal("grow_stack")
		inHook := false
		var nestedErr error
		var nestedRes LNumber
		ctx, cancel := context.WithCancel(context.Background())
		cctx := &countingCancelContext{
			Context: ctx,
			cancel:  cancel,
			onErrCheck: func(call int32) {
				if call == 2 && !inHook {
					inHook = true
					L.Push(growFn)
					L.Push(LNumber(16))
					nestedErr = L.PCall(1, 1, nil)
					if nestedErr == nil {
						nestedRes = L.ToNumber(-1)
						L.Pop(1)
					}
					inHook = false
					if shouldCancel {
						cancel()
					}
				}
			},
		}
		L.SetContext(cctx)
		err := L.DoString("local s = 0\nfor i = 1, 200 do s = s + i end\nreturn s")
		if shouldCancel {
			L.Close()
			if nestedErr != nil || nestedRes != 17 {
				t.Fatalf("cancel after stack growth: nested grow_stack got (%v, %v), want (17, nil)", nestedRes, nestedErr)
			}
			if peakStack <= FramesPerSegment {
				t.Fatalf("cancel after stack growth: expected peak call stack > %d, got %d", FramesPerSegment, peakStack)
			}
			if err == nil || !strings.Contains(err.Error(), "context canceled") {
				t.Fatalf("cancel after stack growth: expected context canceled, got %v", err)
			}
			if !strings.Contains(err.Error(), ":2:") {
				t.Fatalf("cancel after stack growth: expected loop line :2:, got %v", err)
			}
		} else {
			if err != nil {
				L.Close()
				t.Fatalf("continue after stack growth: unexpected error: %v", err)
			}
			got := L.ToNumber(-1)
			L.Pop(1)
			L.Close()
			if nestedErr != nil || nestedRes != 17 {
				t.Fatalf("continue after stack growth: nested grow_stack got (%v, %v), want (17, nil)", nestedRes, nestedErr)
			}
			if peakStack <= FramesPerSegment {
				t.Fatalf("continue after stack growth: expected peak call stack > %d, got %d", FramesPerSegment, peakStack)
			}
			if got != 20100 {
				t.Fatalf("continue after stack growth: got %v, want 20100", got)
			}
		}
	}

	// 4. Slow tailcall (vararg and __call) with call-stack relocation inside Context.Err()
	// under both single-return and MultRet callers.
	tailCases := []struct {
		name string
		src  string
		nret int
	}{
		{
			name: "vararg_single_ret",
			src:  "local function f(...) ran = 1; local x = ...; return x + 1 end; return f(41)",
			nret: 1,
		},
		{
			name: "vararg_multret",
			src:  "local function f(...) ran = 1; local x = ...; return x + 1 end; return f(41)",
			nret: MultRet,
		},
		{
			name: "metacall_single_ret",
			src:  "local f = setmetatable({}, { __call = function(_, x) ran = 1; return x + 1 end }); return f(41)",
			nret: 1,
		},
		{
			name: "metacall_multret",
			src:  "local f = setmetatable({}, { __call = function(_, x) ran = 1; return x + 1 end }); return f(41)",
			nret: MultRet,
		},
	}
	for _, tc := range tailCases {
		L := NewState(Options{
			MinimizeStackMemory: true,
			CallStackSize:       64,
			RegistrySize:        2048,
		})
		var peakStack int
		L.SetGlobal("record_stack_peak", L.NewFunction(func(L *LState) int {
			if len(L.stack.array) > peakStack {
				peakStack = len(L.stack.array)
			}
			return 0
		}))
		if err := L.DoString(`
			function grow_stack(n)
				if n <= 0 then
					record_stack_peak()
					return 1
				end
				return grow_stack(n - 1) + 1
			end
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		fn, err := L.LoadString(tc.src)
		if err != nil {
			L.Close()
			t.Fatal(err)
		}
		growFn := L.GetGlobal("grow_stack")
		inHook := false
		var nestedErr error
		var nestedRes LNumber
		ctx, cancel := context.WithCancel(context.Background())
		cctx := &countingCancelContext{
			Context: ctx,
			cancel:  cancel,
			onErrCheck: func(call int32) {
				if call == 2 && !inHook {
					inHook = true
					L.Push(growFn)
					L.Push(LNumber(16))
					nestedErr = L.PCall(1, 1, nil)
					if nestedErr == nil {
						nestedRes = L.ToNumber(-1)
						L.Pop(1)
					}
					inHook = false
				}
			},
		}
		L.SetContext(cctx)
		L.SetGlobal("ran", LNil)
		baseTop := L.GetTop()
		L.Push(fn)
		callErr := L.PCall(0, tc.nret, nil)
		if callErr != nil {
			L.Close()
			t.Fatalf("%s: unexpected error: %v", tc.name, callErr)
		}
		gotCount := L.GetTop() - baseTop
		gotVal := L.Get(-1)
		L.SetTop(baseTop)
		ranVal := L.GetGlobal("ran")
		L.Close()
		if nestedErr != nil || nestedRes != 17 {
			t.Fatalf("%s: nested grow_stack got (%v, %v), want (17, nil)", tc.name, nestedRes, nestedErr)
		}
		if peakStack <= FramesPerSegment {
			t.Fatalf("%s: expected peak call stack > %d, got %d", tc.name, FramesPerSegment, peakStack)
		}
		if gotCount != 1 || gotVal != LNumber(42) || ranVal != LNumber(1) {
			t.Fatalf("%s: got count=%d val=%v ran=%v, want count=1 val=42 ran=1", tc.name, gotCount, gotVal, ranVal)
		}
	}

	// 5. Go function call (non-tailcall) triggering call-stack relocation under MinimizeStackMemory=true.
	{
		L := NewState(Options{
			MinimizeStackMemory: true,
			CallStackSize:       64,
			RegistrySize:        2048,
		})
		var peakStack int
		L.SetGlobal("record_stack_peak", L.NewFunction(func(L *LState) int {
			if len(L.stack.array) > peakStack {
				peakStack = len(L.stack.array)
			}
			return 0
		}))
		if err := L.DoString(`
			function grow_stack(n)
				if n <= 0 then
					record_stack_peak()
					return 1
				end
				return grow_stack(n - 1) + 1
			end
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		growFn := L.GetGlobal("grow_stack")
		L.SetGlobal("reenter_go", L.NewFunction(func(L *LState) int {
			L.Push(growFn)
			L.Push(LNumber(16))
			if err := L.PCall(1, 1, nil); err != nil {
				L.RaiseError(err.Error())
			}
			res := L.ToNumber(-1)
			L.Pop(1)
			L.Push(res + 25)
			return 1
		}))
		if err := L.DoString(`local v = reenter_go(); return v`); err != nil {
			L.Close()
			t.Fatalf("callGFunction stack relocation: unexpected error: %v", err)
		}
		got := L.ToNumber(-1)
		L.Pop(1)
		L.Close()
		if peakStack <= FramesPerSegment {
			t.Fatalf("callGFunction stack relocation: expected peak call stack > %d, got %d", FramesPerSegment, peakStack)
		}
		if got != 42 {
			t.Fatalf("callGFunction stack relocation: got %v, want 42", got)
		}
	}

	// 6. Removing the context inside Context.Err() while canceling must preserve
	// the cancellation error across all 6 context check sites without nil-pointer panic.
	removeCases := []struct {
		name      string
		triggerOn int32
		run       func(L *LState) error
	}{
		{
			name:      "mainLoop_entry",
			triggerOn: 1,
			run: func(L *LState) error {
				fn, err := L.LoadString(`return 1`)
				if err != nil {
					return err
				}
				L.Push(fn)
				return L.PCall(0, 1, nil)
			},
		},
		{
			name:      "checkCtxSlow_tick",
			triggerOn: 2,
			run: func(L *LState) error {
				fn, err := L.LoadString(`for i = 1, 200 do end; return 1`)
				if err != nil {
					return err
				}
				L.Push(fn)
				return L.PCall(0, 1, nil)
			},
		},
		{
			name:      "opCallMetaV",
			triggerOn: 2,
			run: func(L *LState) error {
				fn, err := L.LoadString(`local t = setmetatable({}, { __call = function() return 1 end }); local r = t(); return r`)
				if err != nil {
					return err
				}
				L.Push(fn)
				return L.PCall(0, 1, nil)
			},
		},
		{
			name:      "opTailCallSlowV",
			triggerOn: 2,
			run: func(L *LState) error {
				fn, err := L.LoadString(`local function f(...) return ... end; return f(1)`)
				if err != nil {
					return err
				}
				L.Push(fn)
				return L.PCall(0, 1, nil)
			},
		},
		{
			name:      "callGFunction_return",
			triggerOn: 2,
			run: func(L *LState) error {
				L.SetGlobal("go_noop", L.NewFunction(func(L *LState) int { return 0 }))
				fn, err := L.LoadString(`go_noop(); return 1`)
				if err != nil {
					return err
				}
				L.Push(fn)
				return L.PCall(0, 1, nil)
			},
		},
		{
			name:      "go_api_call",
			triggerOn: 1,
			run: func(L *LState) error {
				L.Push(L.NewFunction(func(L *LState) int { return 0 }))
				return L.PCall(0, 0, nil)
			},
		},
	}
	for _, tc := range removeCases {
		L := NewState()
		ctx, cancel := context.WithCancel(context.Background())
		cctx := &countingCancelContext{
			Context: ctx,
			cancel:  cancel,
			onErrCheck: func(call int32) {
				if call == tc.triggerOn {
					L.RemoveContext()
					cancel()
				}
			},
		}
		L.SetContext(cctx)
		err := tc.run(L)
		L.Close()
		if err == nil || !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("%s: expected context canceled after RemoveContext in Err(), got %v", tc.name, err)
		}
	}
}

func TestCompareExternalNaNAndJumpEdges(t *testing.T) {
	L := NewState()
	defer L.Close()

	// Custom external LValue holding NaN: z == z must evaluate to false.
	nanVal := extNaNValue(math.NaN())
	fnEq, err := L.LoadString(`local z = ...; return z == z, z ~= z`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fnEq)
	L.Push(nanVal)
	if err := L.PCall(1, 2, nil); err != nil {
		t.Fatal(err)
	}
	eqRes := L.Get(-2)
	neqRes := L.Get(-1)
	L.Pop(2)
	if eqRes != LFalse || neqRes != LTrue {
		t.Fatalf("external NaN comparison: got (%v, %v), want (false, true)", eqRes, neqRes)
	}

	// Same LChannel pushed twice, distinct-address equal strings, __le -> negated swapped __lt,
	// and conditional jump edge cases (TEST/TESTSET followed by OP_NOP, non-JMP after EQ/LT/LE,
	// backward fused LTVN/LEVN, TFORLOOP zero-distance JMP).
	ch := make(LChannel, 1)
	L.SetGlobal("ch1", ch)
	L.SetGlobal("ch2", ch)
	if err := L.DoString(`
		assert(ch1 == ch2)
		local s1, s2 = "abc", "ab" .. "c"
		assert(s1 == s2 and not (s1 ~= s2))
		assert("abc" < "abd" and "abc" <= "abc" and not ("abd" <= "abc"))

		local calls = {}
		local mt = {
			__lt = function(a, b)
				calls[#calls + 1] = a.id .. "<" .. b.id
				return a.v < b.v
			end
		}
		local a = setmetatable({ id = "a", v = 10 }, mt)
		local b = setmetatable({ id = "b", v = 10 }, mt)
		assert(a <= b)
		assert(#calls == 1 and calls[1] == "b<a")

		-- TEST / TESTSET with empty branches (can emit OP_NOP after TEST/TESTSET)
		local function testNoop(x)
			if x then end
			local y = x and x
			local z = x or false
			return y, z
		end
		local y1, z1 = testNoop(42)
		assert(y1 == 42 and z1 == 42)
		local y2, z2 = testNoop(false)
		assert(y2 == false and z2 == false)

		-- Backward fused LTVN / LEVN loops
		local i = 0
		repeat
			i = i + 1
		until not (i < 50)
		assert(i == 50)

		local j = 0
		repeat
			j = j + 1
		until not (j <= 49)
		assert(j == 50)

		-- Empty generic for body (zero-distance JMP after OP_TFORLOOP)
		local t = { a = 1, b = 2, c = 3 }
		for k, v in pairs(t) do end
	`); err != nil {
		t.Fatal(err)
	}

	// Manually construct FunctionProtos for all 7 conditional/test opcodes where the
	// branch takes the shared conditional jump path with an observable non-JMP follower
	// (LOADK R(2)=77 overriding R(2)=5). Incorrectly skipping the follower would return 5.
	makeProto := func(code []uint32, consts []LValue, nregs uint8) *LFunction {
		p := &FunctionProto{
			SourceName:         "synthetic",
			NumUsedRegisters:   nregs,
			Code:               code,
			Constants:          consts,
			DbgSourcePositions: make([]int, len(code)),
		}
		p.ensureConstCache()
		return L.NewFunctionFromProto(p)
	}

	// Constants: K(0)=5, K(1)=10, K(2)=77
	condConsts := []LValue{LNumber(5), LNumber(10), LNumber(77)}
	condCases := []struct {
		name string
		inst uint32
	}{
		{"EQ", opCreateABC(OP_EQ, 1, 0, opRkAsk(0))},
		{"LT", opCreateABC(OP_LT, 1, 0, 1)},
		{"LE", opCreateABC(OP_LE, 1, 0, 0)},
		{"LTVN", opCreateABC(OP_LTVN, 1, 0, 1)},
		{"LEVN", opCreateABC(OP_LEVN, 1, 0, 0)},
		{"TEST", opCreateABC(OP_TEST, 0, 0, 1)},
		{"TESTSET", opCreateABC(OP_TESTSET, 3, 1, 1)},
	}
	for _, tc := range condCases {
		fn := makeProto([]uint32{
			opCreateABx(OP_LOADK, 0, 0), // R(0) = 5
			opCreateABx(OP_LOADK, 1, 1), // R(1) = 10
			opCreateABx(OP_LOADK, 2, 0), // R(2) = 5 (sentinel if follower skipped)
			tc.inst,                     // takes condJmp path
			opCreateABx(OP_LOADK, 2, 2), // R(2) = 77 (observable non-JMP follower)
			opCreateABC(OP_RETURN, 2, 3, 0),
		}, condConsts, 4)
		L.Push(fn)
		if err := L.PCall(0, 2, nil); err != nil {
			t.Fatalf("%s + non-JMP follower: unexpected error: %v", tc.name, err)
		}
		gotR2 := L.ToNumber(-2)
		gotR3 := L.Get(-1)
		L.Pop(2)
		if gotR2 != 77 {
			t.Fatalf("%s + non-JMP follower: R(2) got %v, want 77", tc.name, gotR2)
		}
		if tc.name == "TESTSET" && gotR3 != LNumber(10) {
			t.Fatalf("TESTSET + non-JMP follower: R(3) got %v, want 10", gotR3)
		}
	}
}

func TestIndexFunctionSingleInvocation(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		local function verify(t)
			local n = 0
			setmetatable(t, {
				__index = function()
					n = n + 1
					return n
				end
			})
			local function get(o)
				return o.x
			end
			local a, b = get(t), get(t)
			assert(a == 1 and b == 2 and n == 2,
				string.format("expected (1,2,2), got (%s,%s,%s)", tostring(a), tostring(b), tostring(n)))

			-- Also verify OP_SELF with __index function returning a method
			local m = 0
			setmetatable(t, {
				__index = function()
					m = m + 1
					return function(self) return m end
				end
			})
			local function callSelf(o)
				return o:run()
			end
			local c, d = callSelf(t), callSelf(t)
			assert(c == 1 and d == 2 and m == 2,
				string.format("self expected (1,2,2), got (%s,%s,%s)", tostring(c), tostring(d), tostring(m)))
		end

		-- Dictionary table
		local d = { [false] = 1 }
		verify(d)

		-- Shape table
		local s = { a = 1, b = 2 }
		verify(s)
	`); err != nil {
		t.Fatal(err)
	}
}

func TestPairsSparseMixedAndCursorEdges(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		-- 1. Sparse array with holes (must advance ic.idx to i+1, never ic.idx++)
		local sp = {1, 2, 3, 4, 5}
		sp[2] = nil
		sp[4] = nil
		local sum, cnt = 0, 0
		for k, v in pairs(sp) do
			sum = sum + k * 10 + v
			cnt = cnt + 1
		end
		assert(cnt == 3 and sum == (11 + 33 + 55), "sparse pairs mismatch")

		-- 2. Mixed table with large trailing nil array holes
		local mx = { tag = 7, flag = 9 }
		for i = 1, 4096 do mx[i] = i end
		for i = 2, 4096 do mx[i] = nil end
		local msum, mcnt = 0, 0
		for k, v in pairs(mx) do
			msum = msum + v
			mcnt = mcnt + 1
		end
		assert(mcnt == 3 and msum == 1 + 7 + 9, "mixed sparse-tail mismatch")

		-- 3. C=1, C=2, C=3 loop variables (C=3 must nil-fill extra loop var)
		local rec = { a = 10, b = 20, c = 30 }
		local kcnt = 0
		for k in pairs(rec) do
			kcnt = kcnt + 1
		end
		assert(kcnt == 3)

		local dict = { [false] = 1, a = 2, b = 3 }
		local dkcnt = 0
		for k in pairs(dict) do
			dkcnt = dkcnt + 1
		end
		assert(dkcnt == 3)

		local function checkC3(t)
			local z = "stale"
			for k, v, extra in pairs(t) do
				assert(extra == nil, "3rd loop var must be nil")
				z = extra
			end
			return z
		end
		assert(checkC3(rec) == nil)
		assert(checkC3(dict) == nil)
		assert(checkC3({10, 20, 30}) == nil)

		-- 4. Aliased next, nested cursor collisions (>4 nested loops), delete current key,
		-- and Shape-to-Dictionary transition mid-iteration.
		local nxt = next
		local nsum = 0
		for k, v in nxt, rec do nsum = nsum + v end
		assert(nsum == 60)

		local t1 = { a = 1 }
		local nested = 0
		for _ in pairs(t1) do
			for _ in pairs(t1) do
				for _ in pairs(t1) do
					for _ in pairs(t1) do
						for _ in pairs(t1) do
							nested = nested + 1
						end
					end
				end
			end
		end
		assert(nested == 1)

		local del = { a = 1, b = 2, c = 3, d = 4 }
		local dsum = 0
		for k, v in pairs(del) do
			dsum = dsum + v
			del[k] = nil
		end
		assert(dsum == 10 and next(del) == nil)

		local morph = { a = 1, b = 2, c = 3 }
		local seen = {}
		for k, v in pairs(morph) do
			seen[k] = v
			if k == "a" then
				morph[false] = 99 -- transition Shape -> Dictionary mid-iteration
			end
		end
		assert(seen.a == 1 and seen.b == 2 and seen.c == 3)
	`); err != nil {
		t.Fatal(err)
	}
}

func TestRealGrowthRelocationAndOverflow(t *testing.T) {
	// Real growth & relocation test: CallStackSize=64 with MinimizeStackMemory=true
	// grows 8 -> 16 -> 32 -> 64, and RegistrySize=128 -> >128.
	L := NewState(Options{
		RegistrySize:        128,
		RegistryMaxSize:     8192,
		RegistryGrowStep:    128,
		CallStackSize:       64,
		MinimizeStackMemory: true,
	})
	defer L.Close()

	var peakStackCap int
	var peakRegCap int
	L.SetGlobal("recordPeaks", L.NewFunction(func(L *LState) int {
		if len(L.stack.array) > peakStackCap {
			peakStackCap = len(L.stack.array)
		}
		if len(L.reg.array) > peakRegCap {
			peakRegCap = len(L.reg.array)
		}
		if len(L.reg.array) != cap(L.reg.array) {
			L.RaiseError("registry len != cap: %d != %d", len(L.reg.array), cap(L.reg.array))
		}
		return 0
	}))

	if err := L.DoString(`
		local mt = {}
		mt.__add = function(a, b)
			local d = a.depth
			if d <= 0 then
				recordPeaks()
				return setmetatable({ depth = 0, val = b.val }, mt)
			end
			local l1, l2, l3, l4, l5, l6, l7, l8 = d, d+1, d+2, d+3, d+4, d+5, d+6, d+7
			local sub = setmetatable({ depth = d - 1, val = a.val }, mt) + b
			return setmetatable({ depth = d, val = sub.val + l1 - l1 + 1 }, mt)
		end
		local res = setmetatable({ depth = 24, val = 0 }, mt) + setmetatable({ depth = 0, val = 10 }, mt)
		assert(res.val == 34)
	`); err != nil {
		t.Fatal(err)
	}
	if peakStackCap <= FramesPerSegment {
		t.Fatalf("expected call stack to grow beyond %d, got peak %d", FramesPerSegment, peakStackCap)
	}
	if peakRegCap <= 128 {
		t.Fatalf("expected registry to grow beyond 128, got peak %d", peakRegCap)
	}
	if len(L.reg.array) != cap(L.reg.array) {
		t.Fatalf("registry invariant violated: len=%d cap=%d", len(L.reg.array), cap(L.reg.array))
	}

	// Separate overflow test: CallStackSize=8 must raise stack overflow with accurate line.
	LStack := NewState(Options{
		CallStackSize: 8,
		RegistrySize:  128,
	})
	defer LStack.Close()
	errStack := LStack.DoString("local function r(n)\n  return r(n + 1) + 1\nend\nr(1)")
	if errStack == nil || !strings.Contains(errStack.Error(), "stack overflow") {
		t.Fatalf("expected stack overflow, got %v", errStack)
	}
	if !strings.Contains(errStack.Error(), ":2:") {
		t.Fatalf("expected stack overflow line :2:, got %v", errStack)
	}

	// Registry overflow test: RegistrySize=128, RegistryMaxSize=128.
	LReg := NewState(Options{
		CallStackSize:   64,
		RegistrySize:    128,
		RegistryMaxSize: 128,
	})
	defer LReg.Close()
	errReg := LReg.DoString("local function f(n)\n  local a,b,c,d,e,g,h,i,j,k = 1,2,3,4,5,6,7,8,9,10\n  return f(n + 1) + a\nend\nf(1)")
	if errReg == nil || !strings.Contains(errReg.Error(), "registry overflow") {
		t.Fatalf("expected registry overflow, got %v", errReg)
	}
}

func TestSetSlotNumberGCReachability(t *testing.T) {
	L := NewState()
	defer L.Close()

	var tbCollected, fnCollected int32
	func() {
		tb := newLTable(0, 0)
		runtime.SetFinalizer(tb, func(*LTable) {
			atomic.StoreInt32(&tbCollected, 1)
		})
		fn := L.NewFunction(func(*LState) int { return 0 })
		runtime.SetFinalizer(fn, func(*LFunction) {
			atomic.StoreInt32(&fnCollected, 1)
		})

		L.reg.array[0] = valTable(tb)
		L.reg.array[1] = valFunction(fn)
		setSlotNumber(&L.reg.array[0], 123.5)
		setSlotNumber(&L.reg.array[1], 456.5)

		if !L.reg.array[0].isNumber() || L.reg.array[0].number() != 123.5 || L.reg.array[0].ptr != nil {
			t.Fatalf("setSlotNumber did not clear table ptr: %+v", L.reg.array[0])
		}
		if !L.reg.array[1].isNumber() || L.reg.array[1].number() != 456.5 || L.reg.array[1].ptr != nil {
			t.Fatalf("setSlotNumber did not clear function ptr: %+v", L.reg.array[1])
		}
	}()

	// Run GC while L and L.reg.array remain alive to prove the overwritten
	// live registry slots no longer pin the previous table or closure.
	for i := 0; i < 20 && (atomic.LoadInt32(&tbCollected) == 0 || atomic.LoadInt32(&fnCollected) == 0); i++ {
		runtime.GC()
		runtime.Gosched()
	}
	if atomic.LoadInt32(&tbCollected) == 0 {
		t.Fatalf("table overwritten in live L.reg.array slot was not collected by GC")
	}
	if atomic.LoadInt32(&fnCollected) == 0 {
		t.Fatalf("function overwritten in live L.reg.array slot was not collected by GC")
	}
	runtime.KeepAlive(L)

	// Verify via Lua VM register overwrite as well.
	if err := L.DoString(`
		local x = { a = 1, b = 2 }
		for i = 1, 10 do
			x = i + 0.5
		end
		assert(x == 10.5)
	`); err != nil {
		t.Fatal(err)
	}
}

func TestCoreStructSizesStable(t *testing.T) {
	ptrSize := unsafe.Sizeof(uintptr(0))
	if ptrSize == 8 {
		if got := unsafe.Sizeof(tvalue{}); got != 16 {
			t.Fatalf("amd64 sizeof(tvalue) = %d, want 16", got)
		}
		if got := unsafe.Sizeof(LState{}); got != 352 {
			t.Fatalf("amd64 sizeof(LState) = %d, want 352", got)
		}
		if got := unsafe.Sizeof(LTable{}); got != 112 {
			t.Fatalf("amd64 sizeof(LTable) = %d, want 112", got)
		}
		if got := unsafe.Sizeof(callFrame{}); got != 80 {
			t.Fatalf("amd64 sizeof(callFrame) = %d, want 80", got)
		}
	} else if ptrSize == 4 {
		if got := unsafe.Sizeof(tvalue{}); got != 12 {
			t.Fatalf("386 sizeof(tvalue) = %d, want 12", got)
		}
		if got := unsafe.Sizeof(LState{}); got != 216 {
			t.Fatalf("386 sizeof(LState) = %d, want 216", got)
		}
		if got := unsafe.Sizeof(LTable{}); got != 72 {
			t.Fatalf("386 sizeof(LTable) = %d, want 72", got)
		}
		if got := unsafe.Sizeof(callFrame{}); got != 40 {
			t.Fatalf("386 sizeof(callFrame) = %d, want 40", got)
		}
	}
}
