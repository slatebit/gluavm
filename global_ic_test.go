package lua

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestGlobalFieldDebugGetLocalGenericFor(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		G = setmetatable({}, {
			__index = function(t, k)
				local n1, v1 = debug.getlocal(2, 3)
				local n2, v2 = debug.getlocal(2, 4)
				seen_n1, seen_v1 = n1, (v1 == t)
				seen_n2, seen_v2 = n2, (v2 == k)
				return {10, 20}
			end
		})
		local function probe(self)
			for _, c in ipairs(G.children) do
				result = (result or 0) + c
			end
		end
		result = 0
		probe(1)
	`); err != nil {
		t.Fatal(err)
	}
	if got := L.GetGlobal("result"); got != LNumber(30) {
		t.Fatalf("result = %v, want 30", got)
	}
	if got := L.GetGlobal("seen_n1"); got != LString("(for state)") {
		t.Fatalf("seen_n1 = %v, want (for state)", got)
	}
	if got := L.GetGlobal("seen_v1"); got != LTrue {
		t.Fatalf("seen_v1 = %v, want true", got)
	}
	if got := L.GetGlobal("seen_n2"); got != LString("(for control)") {
		t.Fatalf("seen_n2 = %v, want (for control)", got)
	}
	if got := L.GetGlobal("seen_v2"); got != LTrue {
		t.Fatalf("seen_v2 = %v, want true", got)
	}
}

func TestGlobalFieldDebugGetLocalAssign(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		G = setmetatable({}, {
			__index = function(t, k)
				local n, v = debug.getlocal(2, 2)
				seen_name = n
				seen_match = (v == t)
				return 99
			end
		})
		local function observe()
			local x = "old"
			x = G.k
			return x
		end
		result = observe()
	`); err != nil {
		t.Fatal(err)
	}
	if got := L.GetGlobal("result"); got != LNumber(99) {
		t.Fatalf("result = %v, want 99", got)
	}
	if got := L.GetGlobal("seen_name"); got != LString("(*temporary)") {
		t.Fatalf("seen_name = %v, want (*temporary)", got)
	}
	if got := L.GetGlobal("seen_match"); got != LTrue {
		t.Fatalf("seen_match = %v, want true", got)
	}
}

func TestGlobalFieldFirstAndSecondHopDebugPC(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		local mod = setmetatable({}, {
			__index = function(t, k)
				local info = debug.getinfo(2, "l")
				local n, v = debug.getlocal(2, 1)
				hop2_line = info.currentline
				hop2_name = n
				hop2_val = v
				return 42
			end
		})
		local env = setmetatable({}, {
			__index = function(t, k)
				if k == "missingGlobal" then
					local info = debug.getinfo(2, "l")
					local n, v = debug.getlocal(2, 1)
					hop1_line = info.currentline
					hop1_name = n
					hop1_val = v
					return mod
				end
				return _G[k]
			end
		})
		-- Force env into Dictionary mode (non-Shape) to test Dict env hop1 __index.
		env[1] = 1
		env[1] = nil
		local function probe()
			local sentinel = 71
			return missingGlobal.x
		end
		setfenv(probe, env)
		result = probe()
	`); err != nil {
		t.Fatal(err)
	}
	if got := L.GetGlobal("result"); got != LNumber(42) {
		t.Fatalf("result = %v, want 42", got)
	}
	if got := L.GetGlobal("hop1_name"); got != LString("(*temporary)") {
		t.Fatalf("hop1_name = %v, want (*temporary)", got)
	}
	if got := L.GetGlobal("hop1_val"); got != LNumber(71) {
		t.Fatalf("hop1_val = %v, want 71", got)
	}
	if got := L.GetGlobal("hop2_name"); got != LString("sentinel") {
		t.Fatalf("hop2_name = %v, want sentinel", got)
	}
	if got := L.GetGlobal("hop2_val"); got != LNumber(71) {
		t.Fatalf("hop2_val = %v, want 71", got)
	}
	if L.GetGlobal("hop1_line") != L.GetGlobal("hop2_line") {
		t.Fatalf("hop1_line=%v != hop2_line=%v", L.GetGlobal("hop1_line"), L.GetGlobal("hop2_line"))
	}
}

func TestGlobalFieldZeroIDTableCollision(t *testing.T) {
	L := NewState()
	defer L.Close()

	m1 := &LTable{}
	m2 := &LTable{}
	m1.RawSetString("x", LNumber(1))
	m2.RawSetString("e", LNumber(2))
	if m1.icID != 0 || m2.icID != 0 {
		t.Fatalf("expected zero-value LTables to have icID==0, got %d, %d", m1.icID, m2.icID)
	}

	L.SetGlobal("M", m1)
	if err := L.DoString(`
		function readM()
			return M.x
		end
		r1 = readM()
	`); err != nil {
		t.Fatal(err)
	}
	if got := L.GetGlobal("r1"); got != LNumber(1) {
		t.Fatalf("r1 = %v, want 1", got)
	}

	// Replace global M with another zero-icID table colliding at the same slot.
	L.SetGlobal("M", m2)
	if err := L.DoString(`r2 = readM()`); err != nil {
		t.Fatal(err)
	}
	if got := L.GetGlobal("r2"); got != LNil {
		t.Fatalf("r2 = %v, want nil (zero-icID table must never false-hit)", got)
	}
	if m1.icID != 0 || m2.icID != 0 {
		t.Fatalf("read path mutated zero-value table icID: %d, %d", m1.icID, m2.icID)
	}
}

func TestGlobalFieldMultiLineLineNumbers(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		local function ok1(x)
			return math.abs(x)
		end
		local function ok2(x)
			return math["abs"](x)
		end
		local function ml1(x)
			return math
				.abs(x)
		end
		local function ml2(x)
			return math[
				"abs"
			](x)
		end
		r1, r2, r3, r4 = ok1(-1), ok2(-2), ml1(-3), ml2(-4)

		-- Verify error line number on multi-line non-table indexing.
		BadGlobal = 123
		local function errML()
			return BadGlobal
				.foo
		end
		ok_err, msg_err = pcall(errML)
	`); err != nil {
		t.Fatal(err)
	}
	for i, want := range []LNumber{1, 2, 3, 4} {
		name := fmt.Sprintf("r%d", i+1)
		if got := L.GetGlobal(name); got != want {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
	}
	if L.GetGlobal("ok_err") != LFalse {
		t.Fatalf("expected errML to fail")
	}
}

func TestGlobalFieldYieldInMetamethod(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		G = setmetatable({}, {
			__index = function(t, k)
				coroutine.yield(123)
				return 1
			end
		})
		local co = coroutine.create(function()
			local a = 10
			local ok, err = pcall(function() return G.x end)
			return a, ok, err
		end)
		st, a, ok, err = coroutine.resume(co)
		co_status = coroutine.status(co)
	`); err != nil {
		t.Fatal(err)
	}
	if L.GetGlobal("st") != LTrue {
		t.Fatalf("resume failed: %v", L.GetGlobal("st"))
	}
	if L.GetGlobal("a") != LNumber(10) {
		t.Fatalf("local a corrupted: %v", L.GetGlobal("a"))
	}
	if L.GetGlobal("ok") != LFalse {
		t.Fatalf("expected pcall to fail on yield across metamethod")
	}
	if msg := L.GetGlobal("err").String(); !strings.Contains(msg, "yield") {
		t.Fatalf("unexpected error message: %q", msg)
	}
	if L.GetGlobal("co_status") != LString("dead") {
		t.Fatalf("co_status = %v, want dead", L.GetGlobal("co_status"))
	}
}

func TestGlobalFieldRegisterModuleReentryAndReuse(t *testing.T) {
	L := NewState()
	defer L.Close()

	// Part 1: _LOADED.__newindex re-entrancy installing a write IC before RegisterModule returns.
	if err := L.DoString(`
		function put(m, v)
			m.x = v
		end
		function getM()
			return ReMod.x
		end
		setmetatable(package.loaded, {
			__newindex = function(t, k, m)
				if k == "ReMod" then
					put(m, 1)
				end
				rawset(t, k, m)
			end
		})
	`); err != nil {
		t.Fatal(err)
	}
	L.RegisterModule("ReMod", map[string]LGFunction{
		"x": func(L *LState) int { L.Push(LNumber(0)); return 1 },
	})
	if err := L.DoString(`
		v1 = getM()
		put(ReMod, 2)
		v2 = getM()
	`); err != nil {
		t.Fatal(err)
	}
	if got := L.GetGlobal("v1"); got != LNumber(1) {
		t.Fatalf("v1 = %v, want 1", got)
	}
	if got := L.GetGlobal("v2"); got != LNumber(2) {
		t.Fatalf("v2 = %v, want 2 (overwrite via write IC must be visible)", got)
	}

	// Part 2: FindTable reusing an existing Shape table across empty / overwrite / new-field cases,
	// preserving next() continuation after key deletion.
	L2 := NewState()
	defer L2.Close()
	if err := L2.DoString(`
		M_empty = {a = 1, b = 2, c = 3}
		k_empty = next(M_empty)
		M_empty[k_empty] = nil

		M_over = {a = 1, b = 2, c = 3}
		k_over = next(M_over)
		M_over[k_over] = nil

		M_new = {a = 1, b = 2, c = 3}
	`); err != nil {
		t.Fatal(err)
	}
	dummy := func(L *LState) int { return 0 }
	L2.RegisterModule("M_empty", map[string]LGFunction{})
	L2.RegisterModule("M_over", map[string]LGFunction{"a": dummy})
	L2.RegisterModule("M_new", map[string]LGFunction{"extra": dummy})

	if err := L2.DoString(`
		local function countRest(tb, k)
			local cnt = 0
			while true do
				local nk, nv = next(tb, k)
				if nk == nil then break end
				cnt = cnt + 1
				k = nk
			end
			return cnt
		end
		c_empty = countRest(M_empty, k_empty)
		c_over = countRest(M_over, k_over)
		has_extra = (type(M_new.extra) == "function")
	`); err != nil {
		t.Fatal(err)
	}
	if got := L2.GetGlobal("c_empty"); got != LNumber(2) {
		t.Fatalf("c_empty = %v, want 2", got)
	}
	if got := L2.GetGlobal("c_over"); got != LNumber(2) {
		t.Fatalf("c_over = %v, want 2", got)
	}
	if got := L2.GetGlobal("has_extra"); got != LTrue {
		t.Fatalf("has_extra = %v, want true", got)
	}
}

func TestGlobalFieldNestedOpenLibs(t *testing.T) {
	L := NewState(Options{SkipOpenLibs: true})
	defer L.Close()

	// Pre-populate a user global before OpenLibs; verify it stays intact.
	L.SetGlobal("userPre", LNumber(777))
	L.OpenLibs()
	// Repeated OpenLibs call must remain safe and preserve userPre.
	L.OpenLibs()
	if got := L.GetGlobal("userPre"); got != LNumber(777) {
		t.Fatalf("userPre = %v, want 777", got)
	}
	if err := L.DoString(`
		res = math.abs(-5) + tonumber("3")
	`); err != nil {
		t.Fatal(err)
	}
	if got := L.GetGlobal("res"); got != LNumber(8) {
		t.Fatalf("res = %v, want 8", got)
	}
}

func TestGlobalFieldMixedDictShapeEnv(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		local function factory()
			return function()
				return math.pi
			end
		end
		local a = factory()
		local b = factory()
		setfenv(b, setmetatable({marker = 1}, {__index = _G}))

		local c = factory()
		local ownNilEnv = setmetatable({math = 1, marker = 2}, {__index = _G})
		ownNilEnv.math = nil
		setfenv(c, ownNilEnv)

		local s = 0
		for i = 1, 200 do
			s = s + a() + b() + c()
		end
		ok = (math.abs(s - 200 * 3 * math.pi) < 1e-9)
	`); err != nil {
		t.Fatal(err)
	}
	if L.GetGlobal("ok") != LTrue {
		t.Fatalf("mixed dict/shape env test failed")
	}
}

func TestGlobalFieldHighConstants(t *testing.T) {
	// Verify all 5 (Bx, RK) constant-index combinations execute accurately and fuse iff RK <= 255.
	cases := []struct {
		name      string
		preConsts int
		lowField  bool
		wantFused bool
	}{
		{"bx_511_rk_low", 505, true, true},
		{"bx_512_rk_low", 515, true, true},
		{"bx_600_rk_low", 600, true, true},
		{"bx_600_rk_high", 600, false, false},
		{"bx_low_rk_300", 300, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			L := NewState()
			defer L.Close()
			var sb strings.Builder
			sb.WriteString("HighMod = { lowf = 7, highf = 13 }\n")
			sb.WriteString("function run()\n  local _c\n")
			if tc.lowField {
				sb.WriteString("  _c = 'lowf'\n")
			}
			if tc.name == "bx_low_rk_300" {
				sb.WriteString("  _c = HighMod\n")
			}
			for i := 0; i < tc.preConsts; i++ {
				fmt.Fprintf(&sb, "  _c = 'pad_%d'\n", i)
			}
			if tc.lowField {
				sb.WriteString("  return HighMod.lowf\n")
			} else {
				sb.WriteString("  return HighMod.highf\n")
			}
			sb.WriteString("end\nresult = run()\n")
			if err := L.DoString(sb.String()); err != nil {
				t.Fatal(err)
			}
			fn := L.GetGlobal("run").(*LFunction)
			validateProtoBytecode(t, fn.Proto)
			hasGks := protoHasOpcode(fn.Proto, OP_GETGLOBALKS)
			if hasGks != tc.wantFused {
				t.Fatalf("hasGks = %v, want %v", hasGks, tc.wantFused)
			}
			want := LNumber(13)
			if tc.lowField {
				want = 7
			}
			if got := L.GetGlobal("result"); got != want {
				t.Fatalf("result = %v, want %v", got, want)
			}
		})
	}
}

func findOpcodePC(proto *FunctionProto, op int) (int, bool) {
	for i, inst := range proto.Code {
		if opGetOpCode(inst) == op {
			return i + 1, true // mainLoop pc value after fetching inst at i
		}
	}
	return 0, false
}

func TestGlobalFieldWhiteBoxModesAndFusionRules(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		MyShape = { FACTOR = 2.5 }
		function fMath(x) return math.abs(x) end
		function fShape() return MyShape.FACTOR end
		function fBuiltin(x) return type(x) end
		function fML1(x)
			return math
				.abs(x)
		end
		function fML2(x)
			return math[
				"abs"
			](x)
		end
		function fAssign()
			local x = 0
			x = math.pi
			return x
		end
		function fGenFor()
			local s = 0
			for _, v in ipairs(MyShape) do s = s + v end
			return s
		end
		r1 = fMath(-4)
		r2 = fShape()
		r3 = fBuiltin(1)
	`); err != nil {
		t.Fatal(err)
	}

	// Verify fusion emission rules.
	fMath := L.GetGlobal("fMath").(*LFunction)
	fShape := L.GetGlobal("fShape").(*LFunction)
	fBuiltin := L.GetGlobal("fBuiltin").(*LFunction)
	fML1 := L.GetGlobal("fML1").(*LFunction)
	fML2 := L.GetGlobal("fML2").(*LFunction)
	fAssign := L.GetGlobal("fAssign").(*LFunction)

	validateProtoBytecode(t, fMath.Proto)
	validateProtoBytecode(t, fShape.Proto)
	validateProtoBytecode(t, fML1.Proto)
	validateProtoBytecode(t, fML2.Proto)
	validateProtoBytecode(t, fAssign.Proto)

	if !protoHasOpcode(fMath.Proto, OP_GETGLOBALKS) {
		t.Fatalf("expected OP_GETGLOBALKS in fMath")
	}
	if !protoHasOpcode(fShape.Proto, OP_GETGLOBALKS) {
		t.Fatalf("expected OP_GETGLOBALKS in fShape")
	}
	if protoHasOpcode(fML1.Proto, OP_GETGLOBALKS) {
		t.Fatalf("multi-line dot access must not fuse")
	}
	if protoHasOpcode(fML2.Proto, OP_GETGLOBALKS) {
		t.Fatalf("multi-line bracket access must not fuse")
	}
	if protoHasOpcode(fAssign.Proto, OP_GETGLOBALKS) {
		t.Fatalf("local reassignment (a != b) must not fuse")
	}

	// Verify white-box IC entries.
	pcMath, ok := findOpcodePC(fMath.Proto, OP_GETGLOBALKS)
	if !ok {
		t.Fatal("missing OP_GETGLOBALKS in fMath")
	}
	icMathIdx := ((fMath.Proto.icID << 4) ^ fMath.Proto.icID ^ uint64(pcMath)) & fieldICMask
	icMath := L.ic.entries[icMathIdx]
	mathTbl := L.GetGlobal("math").(*LTable)
	if icMath.protoID != fMath.Proto.icID || icMath.pc != uint32(pcMath) ||
		icMath.a != L.G.Global.icID || icMath.b != mathTbl.icID ||
		(icMath.data&icModeMask) != icModeStableSlot || (icMath.data&icGksShapeBit) != 0 {
		t.Fatalf("unexpected fMath GKS IC: %+v (want Dict GKS for math.icID=%d)", icMath, mathTbl.icID)
	}
	// Verify paired GETTABLEKS sits in a different bucket.
	icPairIdx := ((fMath.Proto.icID << 4) ^ fMath.Proto.icID ^ uint64(pcMath+1)) & fieldICMask
	if icPairIdx == icMathIdx {
		t.Fatalf("GETGLOBALKS and paired GETTABLEKS collided in bucket %d", icMathIdx)
	}

	pcShape, ok := findOpcodePC(fShape.Proto, OP_GETGLOBALKS)
	if !ok {
		t.Fatal("missing OP_GETGLOBALKS in fShape")
	}
	icShapeIdx := ((fShape.Proto.icID << 4) ^ fShape.Proto.icID ^ uint64(pcShape)) & fieldICMask
	icShape := L.ic.entries[icShapeIdx]
	myShape := L.GetGlobal("MyShape").(*LTable)
	if myShape.record == nil {
		t.Fatal("expected MyShape to stay in Shape mode")
	}
	if icShape.protoID != fShape.Proto.icID || icShape.pc != uint32(pcShape) ||
		icShape.a != L.G.Global.icID || icShape.b != myShape.record.shapeID ||
		(icShape.data&icModeMask) != icModeStableSlot || (icShape.data&icGksShapeBit) == 0 {
		t.Fatalf("unexpected fShape GKS IC: %+v (want Shape GKS for shapeID=%d)", icShape, myShape.record.shapeID)
	}

	pcBuiltin, ok := findOpcodePC(fBuiltin.Proto, OP_GETGLOBAL)
	if !ok {
		t.Fatal("missing OP_GETGLOBAL in fBuiltin")
	}
	icBIdx := ((fBuiltin.Proto.icID << 4) ^ fBuiltin.Proto.icID ^ uint64(pcBuiltin)) & fieldICMask
	icB := L.ic.entries[icBIdx]
	if icB.protoID != fBuiltin.Proto.icID || icB.pc != uint32(pcBuiltin) ||
		icB.a != L.G.Global.icID || icB.b != 0 ||
		(icB.data&icModeMask) != icModeStableSlot {
		t.Fatalf("unexpected fBuiltin StableSlot IC: %+v", icB)
	}
}

func TestGlobalFieldDictToShapeEnvToDict(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		function f()
			return math.pi
		end
		v1 = f()
	`); err != nil {
		t.Fatal(err)
	}
	fn := L.GetGlobal("f").(*LFunction)
	pcGks, ok := findOpcodePC(fn.Proto, OP_GETGLOBALKS)
	if !ok {
		t.Fatal("expected OP_GETGLOBALKS in f")
	}
	icIdx := ((fn.Proto.icID << 4) ^ fn.Proto.icID ^ uint64(pcGks)) & fieldICMask
	origIC := L.ic.entries[icIdx]
	if (origIC.data&icModeMask) != icModeStableSlot || origIC.b == 0 {
		t.Fatalf("expected 2-hop GKS IC, got %+v", origIC)
	}

	// Switch env to Shape table missing "math", execute pcall(f), then restore _G.
	if err := L.DoString(`
		local shapeEnv = {tag = 1}
		setfenv(f, shapeEnv)
		ok_miss = pcall(f)
		setfenv(f, _G)
		v2 = f()
	`); err != nil {
		t.Fatal(err)
	}
	if L.GetGlobal("ok_miss") != LFalse {
		t.Fatalf("expected missing math call in shapeEnv to fail")
	}
	if L.GetGlobal("v2") != L.GetGlobal("v1") {
		t.Fatalf("v2=%v != v1=%v", L.GetGlobal("v2"), L.GetGlobal("v1"))
	}
	afterIC := L.ic.entries[icIdx]
	if afterIC != origIC {
		t.Fatalf("GKS IC was clobbered or corrupted by Shape low-prio read: got %+v, want %+v", afterIC, origIC)
	}
}

func TestGlobalFieldMixedDictShapeEnvNoEviction(t *testing.T) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		local function factoryGks()
			return function() return math.pi end
		end
		local function factoryGlobal()
			return function() return type(1) end
		end
		gksA = factoryGks()
		gksB = factoryGks()
		setfenv(gksB, setmetatable({marker = 1}, {__index = _G}))

		glbA = factoryGlobal()
		glbB = factoryGlobal()
		local ownNilEnv = setmetatable({type = 1, marker = 2}, {__index = _G})
		ownNilEnv.type = nil
		setfenv(glbB, ownNilEnv)

		local ga, gb = gksA, gksB
		local la, lb = glbA, glbB
		local pi = math.pi
		local ok = true
		for i = 1, 50 do
			if ga() ~= pi or gb() ~= pi then ok = false end
			if la() ~= "number" or lb() ~= "number" then ok = false end
		end
		-- End directly with gb() and lb() so if low-prio Shape IC evicted mode 01, we catch it immediately.
		if gb() ~= pi or lb() ~= "number" then ok = false end
		mixed_ok = ok
	`); err != nil {
		t.Fatal(err)
	}
	if L.GetGlobal("mixed_ok") != LTrue {
		t.Fatal("mixed_ok was false")
	}

	gksA := L.GetGlobal("gksA").(*LFunction)
	pcGks, ok := findOpcodePC(gksA.Proto, OP_GETGLOBALKS)
	if !ok {
		t.Fatal("expected OP_GETGLOBALKS")
	}
	icGks := L.ic.entries[((gksA.Proto.icID<<4)^gksA.Proto.icID^uint64(pcGks))&fieldICMask]
	if icGks.protoID != gksA.Proto.icID || icGks.pc != uint32(pcGks) ||
		(icGks.data&icModeMask) != icModeStableSlot || icGks.b == 0 {
		t.Fatalf("2-hop GKS IC evicted by Shape missing read: %+v", icGks)
	}

	glbA := L.GetGlobal("glbA").(*LFunction)
	pcGlb, ok := findOpcodePC(glbA.Proto, OP_GETGLOBAL)
	if !ok {
		t.Fatal("expected OP_GETGLOBAL")
	}
	icGlb := L.ic.entries[((glbA.Proto.icID<<4)^glbA.Proto.icID^uint64(pcGlb))&fieldICMask]
	if icGlb.protoID != glbA.Proto.icID || icGlb.pc != uint32(pcGlb) ||
		(icGlb.data&icModeMask) != icModeStableSlot || icGlb.b != 0 {
		t.Fatalf("StableSlot IC evicted by Shape own-nil read: %+v", icGlb)
	}
}

func TestGlobalFieldLargeModuleSlotFallback(t *testing.T) {
	L := NewState()
	defer L.Close()

	// Construct a WatchedAll Dictionary module with > 16384 slots so a live string key
	// resides at modSlot > icGksModMask (16383).
	mod := L.CreateTable(0, 20000)
	var targetKey string
	var targetSlot uint32
	for i := 0; i < 20000; i++ {
		k := fmt.Sprintf("k_%d", i)
		mod.RawSetString(k, LNumber(i+1))
	}
	for i := len(mod.nodes) - 1; i > int(icGksModMask); i-- {
		if mod.nodes[i].state == nodeLive && mod.nodes[i].key.isString() {
			targetKey = mod.nodes[i].key.str()
			targetSlot = uint32(i)
			break
		}
	}
	if targetKey == "" || targetSlot <= icGksModMask {
		t.Fatalf("failed to find live key at slot > %d (len=%d)", icGksModMask, len(mod.nodes))
	}
	mod.flags |= tableFlagWatchedAll
	mod.ver++
	L.SetGlobal("BigMod", mod)
	L.G.Global.armWatchedKey("BigMod", mod)

	if err := L.DoString(fmt.Sprintf(`
		function readBig()
			return BigMod.%s
		end
	`, targetKey)); err != nil {
		t.Fatal(err)
	}
	want := mod.RawGetString(targetKey)
	fn := L.GetGlobal("readBig").(*LFunction)
	pcGks, ok := findOpcodePC(fn.Proto, OP_GETGLOBALKS)
	if !ok {
		t.Fatal("expected OP_GETGLOBALKS")
	}
	icIdx := ((fn.Proto.icID << 4) ^ fn.Proto.icID ^ uint64(pcGks)) & fieldICMask
	for iter := 0; iter < 6; iter++ {
		// Unrelated non-string key churn forces paired OP_GETTABLEKS slow path;
		// GKS 1-hop entry must never be cleared to protoID==0 for an unencodable slot.
		mod.RawSet(LBool(true), LNumber(iter))
		mod.RawSet(LBool(true), LNil)
		L.Push(fn)
		L.Call(0, 1)
		got := L.Get(-1)
		L.Pop(1)
		if got != want {
			t.Fatalf("iter %d: got %v, want %v", iter, got, want)
		}
		icGks := L.ic.entries[icIdx]
		if icGks.protoID != fn.Proto.icID || (icGks.data&icModeMask) != icModeStableSlot || icGks.b != 0 {
			t.Fatalf("iter %d: large module slot must keep 1-hop StableSlot (b==0), got %+v", iter, icGks)
		}
	}
	icPair := L.ic.entries[((fn.Proto.icID<<4)^fn.Proto.icID^uint64(pcGks+1))&fieldICMask]
	if icPair.protoID != fn.Proto.icID || icPair.pc != uint32(pcGks+1) ||
		(icPair.data&icModeMask) != icModeDict || icPair.data != targetSlot {
		t.Fatalf("paired OP_GETTABLEKS must cache 30-bit Dict slot %d, got %+v", targetSlot, icPair)
	}
}

func TestGlobalFieldExternalProtoValidation(t *testing.T) {
	expectPanic := func(name string, fp *FunctionProto) {
		t.Helper()
		L := NewState()
		defer L.Close()
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("%s: expected panic from external FunctionProto validation, got nil", name)
			}
		}()
		_ = L.NewFunctionFromProto(fp)
	}

	baseConsts := []LValue{LString("math"), LString("pi"), LNumber(42)}

	// 1. Register out of range.
	expectPanic("reg_oob", &FunctionProto{
		NumUsedRegisters: 1,
		Constants:        baseConsts,
		Code: []uint32{
			opCreateABx(OP_GETGLOBALKS, 1, 0),
			opCreateABC(OP_GETTABLEKS, 1, 1, opRkAsk(1)),
			opCreateABC(OP_RETURN, 0, 1, 0),
		},
	})
	// 2. Global constant out of range.
	expectPanic("const_oob", &FunctionProto{
		NumUsedRegisters: 2,
		Constants:        baseConsts,
		Code: []uint32{
			opCreateABx(OP_GETGLOBALKS, 0, 9),
			opCreateABC(OP_GETTABLEKS, 0, 0, opRkAsk(1)),
			opCreateABC(OP_RETURN, 0, 1, 0),
		},
	})
	// 3. Non-string global constant.
	expectPanic("non_string_global", &FunctionProto{
		NumUsedRegisters: 2,
		Constants:        baseConsts,
		Code: []uint32{
			opCreateABx(OP_GETGLOBALKS, 0, 2),
			opCreateABC(OP_GETTABLEKS, 0, 0, opRkAsk(1)),
			opCreateABC(OP_RETURN, 0, 1, 0),
		},
	})
	// 4. Terminal pair with no successor (pc+2 >= nCode).
	expectPanic("terminal_pair", &FunctionProto{
		NumUsedRegisters: 2,
		Constants:        baseConsts,
		Code: []uint32{
			opCreateABx(OP_GETGLOBALKS, 0, 0),
			opCreateABC(OP_GETTABLEKS, 0, 0, opRkAsk(1)),
		},
	})
	// 5. Next instruction not matching GETTABLEKS (different A).
	expectPanic("mismatch_pair_reg", &FunctionProto{
		NumUsedRegisters: 2,
		Constants:        baseConsts,
		Code: []uint32{
			opCreateABx(OP_GETGLOBALKS, 0, 0),
			opCreateABC(OP_GETTABLEKS, 1, 0, opRkAsk(1)),
			opCreateABC(OP_RETURN, 0, 1, 0),
		},
	})
	// 6. Paired GETTABLEKS with non-RK C.
	expectPanic("non_rk_field", &FunctionProto{
		NumUsedRegisters: 2,
		Constants:        baseConsts,
		Code: []uint32{
			opCreateABx(OP_GETGLOBALKS, 0, 0),
			opCreateABC(OP_GETTABLEKS, 0, 0, 1),
			opCreateABC(OP_RETURN, 0, 1, 0),
		},
	})
	// 7. Paired GETTABLEKS with non-string field constant.
	expectPanic("non_string_field", &FunctionProto{
		NumUsedRegisters: 2,
		Constants:        baseConsts,
		Code: []uint32{
			opCreateABx(OP_GETGLOBALKS, 0, 0),
			opCreateABC(OP_GETTABLEKS, 0, 0, opRkAsk(2)),
			opCreateABC(OP_RETURN, 0, 1, 0),
		},
	})
}

func TestGlobalFieldContextDebugLine(t *testing.T) {
	L := NewState()
	defer L.Close()
	fn, err := L.LoadString("local x = math.pi\nfor i = 1, 128 do end\nreturn x")
	if err != nil {
		t.Fatal(err)
	}
	if !protoHasOpcode(fn.Proto, OP_GETGLOBALKS) {
		t.Fatal("expected OP_GETGLOBALKS")
	}
	var observedLine int
	var observedCalls int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cctx := &countingCancelContext{
		Context: ctx,
		cancel:  cancel,
		onErrCheck: func(call int32) {
			if call == 2 {
				if dbg, ok := L.GetStack(0); ok {
					_, _ = L.GetInfo("l", dbg, LNil)
					observedLine = dbg.CurrentLine
					atomic.AddInt32(&observedCalls, 1)
				}
			}
		},
	}
	L.SetContext(cctx)
	L.Push(fn)
	if err := L.PCall(0, 1, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if L.Get(-1) != L.GetGlobal("math").(*LTable).RawGetString("pi") {
		t.Fatalf("unexpected result: %v", L.Get(-1))
	}
	L.Pop(1)
	if atomic.LoadInt32(&observedCalls) != 1 {
		t.Fatalf("observedCalls = %d, want 1", observedCalls)
	}
	if observedLine != -1 {
		t.Fatalf("cold 2-hop own-field hit must not prematurely sync cf.Pc: observedLine = %d, want -1", observedLine)
	}
}

func TestGlobalFieldWatchAutoRehashAndLifecycle(t *testing.T) {
	// 1. RegisterAfterAuto: explicit arming clears nodeFlagAutoWatched.
	L := NewState()
	defer L.Close()
	if err := L.DoString(`ExplicitMod = {}`); err != nil {
		t.Fatal(err)
	}
	expTbl := L.GetGlobal("ExplicitMod").(*LTable)
	if !L.G.Global.armWatchedKey("ExplicitMod", expTbl) {
		t.Fatal("armWatchedKey failed")
	}
	L.SetGlobal("ExplicitMod", LNil)
	if (L.G.Global.flags & tableFlagAutoWatchDisabled) != 0 {
		t.Fatalf("deleting an explicitly armed key must not disable auto-watching")
	}

	// 2. ManyAutoGlobalsDelete + UniqueKeyChurn: deleting auto-watched key disables future auto-watching.
	if err := L.DoString(`
		AutoA = {}
		AutoB = {}
		AutoA = nil
		AutoB = nil
		for i = 1, 200 do
			_G["tmp_u_" .. i] = {}
			_G["tmp_u_" .. i] = nil
		end
		ok_math = (math.abs(-9) == 9)
	`); err != nil {
		t.Fatal(err)
	}
	if (L.G.Global.flags & tableFlagAutoWatchDisabled) == 0 {
		t.Fatalf("expected tableFlagAutoWatchDisabled after deleting auto-watched key")
	}
	if L.GetGlobal("ok_math") != LTrue {
		t.Fatalf("math.abs failed after churn")
	}

	// 3. Deterministic same-capacity rehash Tests A & B (capacity 4: a->1, d->1, b->0, x->3).
	if (hashString("a")&3) == 1 && (hashString("d")&3) == 1 && (hashString("b")&3) == 0 && (hashString("x")&3) == 3 {
		// Case A: watched key d stays at slot 1 -> ver increments, icID stays UNCHANGED.
		tA := newLTable(0, 0)
		tA.RawSetString("d", LNumber(10))
		tA.armWatchedKey("d", nil)
		tA.RawSetString("a", LNumber(1))
		tA.RawSetString("b", LNumber(2))
		tA.RawSetString("a", LNil)
		tA.RawSetString("b", LNil)
		idBeforeA := tA.icID
		verBeforeA := tA.ver
		tA.RawSetString("x", LNumber(3)) // triggers same-capacity rehash
		if tA.ver <= verBeforeA {
			t.Fatalf("case A expected ver increment")
		}
		if tA.icID != idBeforeA {
			t.Fatalf("case A: watched key d did not move, expected icID unchanged (%d != %d)", tA.icID, idBeforeA)
		}

		// Case B: watched key d collided at slot 2, moves to slot 1 -> icID MUST change.
		tB := newLTable(0, 0)
		tB.RawSetString("a", LNumber(1))
		tB.RawSetString("d", LNumber(20))
		tB.armWatchedKey("d", nil)
		tB.RawSetString("b", LNumber(2))
		tB.RawSetString("a", LNil)
		tB.RawSetString("b", LNil)
		idBeforeB := tB.icID
		tB.RawSetString("x", LNumber(3)) // triggers same-capacity rehash moving d from 2 -> 1
		if tB.icID == idBeforeB {
			t.Fatalf("case B: watched key d moved slot 2->1, expected icID to change")
		}
		if got := tB.RawGetString("d"); got != LNumber(20) {
			t.Fatalf("case B d = %v, want 20", got)
		}

		// Case C: WatchedAll table moving only non-string key during rehash keeps icID unchanged.
		tC := newLTable(0, 0)
		tC.RawSetString("d", LNumber(30))
		tC.flags |= tableFlagWatchedAll
		tC.RawSet(LFalse, LNumber(1))
		tC.RawSet(LTrue, LNumber(2))
		tC.RawSet(LFalse, LNil)
		tC.RawSet(LTrue, LNil)
		idBeforeC := tC.icID
		tC.RawSet(LNumber(-5), LNumber(99))
		if tC.icID != idBeforeC {
			t.Fatalf("case C: non-string rehash without moving string key d changed icID (%d != %d)", tC.icID, idBeforeC)
		}
	}

	// 4. Nested OpenLibs via __newindex hook on Registry preserves inOpenLibs until outermost return.
	L3 := NewState(Options{SkipOpenLibs: true})
	defer L3.Close()
	nestedTriggered := false
	innerStillInOpenLibs := false
	regTbl := L3.Get(RegistryIndex).(*LTable)
	regMt := L3.NewTable()
	regMt.RawSetString("__newindex", L3.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if !nestedTriggered && k == LString("_LOADERS") {
			nestedTriggered = true
			ls.OpenLibs()
			innerStillInOpenLibs = ls.G.inOpenLibs
		}
		return 0
	}))
	L3.SetMetatable(regTbl, regMt)
	L3.OpenLibs()
	if !nestedTriggered {
		t.Fatalf("expected nested OpenLibs hook to trigger")
	}
	if !innerStillInOpenLibs {
		t.Fatalf("inner OpenLibs prematurely cleared outer inOpenLibs flag")
	}
	if (L3.G.Global.flags & tableFlagWatchedKeys) == 0 {
		t.Fatalf("expected _G to have tableFlagWatchedKeys after nested OpenLibs")
	}
	if L3.G.inOpenLibs {
		t.Fatalf("inOpenLibs leaked true after nested OpenLibs")
	}

	// 5. Sequential NewState() must not bump globalTableICID via spurious watchpoint invalidation.
	L4 := NewState()
	id1 := globalTableICID.Load()
	L5 := NewState()
	id2 := globalTableICID.Load()
	L6 := NewState()
	id3 := globalTableICID.Load()
	L4.Close()
	L5.Close()
	L6.Close()
	if (id2 - id1) != (id3 - id2) {
		t.Fatalf("inconsistent globalTableICID delta across NewState: %d vs %d", id2-id1, id3-id2)
	}
}

func callZeroArg(t *testing.T, L *LState, fn *LFunction) LValue {
	t.Helper()
	L.Push(fn)
	L.Call(0, 1)
	v := L.Get(-1)
	L.Pop(1)
	return v
}

func setFieldLua(t *testing.T, L *LState, tb *LTable, key string, val LValue) {
	t.Helper()
	// Use constant-key OP_SETTABLEKS with zero global accesses so Shape transitions stay in Shape mode.
	fn, err := L.LoadString(fmt.Sprintf("local t, v = ...; t.%s = v", key))
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn)
	L.Push(tb)
	L.Push(val)
	L.Call(2, 0)
}

func TestGlobalFieldAdaptivePhaseShiftAndPolymorphicWhiteBox(t *testing.T) {
	// Drive all white-box IC checks directly from Go so outer Lua chunk instructions
	// can never collide with inner IC buckets regardless of Proto ID assignment.

	// 1. Shape growth re-fuses onto the new shapeID after 16 mismatches.
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		M = {x = 1}
		function readM()
			return M.x
		end
	`); err != nil {
		t.Fatal(err)
	}
	fn := L.GetGlobal("readM").(*LFunction)
	pcGks, ok := findOpcodePC(fn.Proto, OP_GETGLOBALKS)
	if !ok {
		t.Fatal("expected OP_GETGLOBALKS")
	}
	mTbl := L.GetGlobal("M").(*LTable)
	if got := callZeroArg(t, L, fn); got != LNumber(1) {
		t.Fatalf("initial readM = %v, want 1", got)
	}
	setFieldLua(t, L, mTbl, "y", LNumber(2))
	setFieldLua(t, L, mTbl, "z", LNumber(3))
	for i := 0; i < 40; i++ {
		if got := callZeroArg(t, L, fn); got != LNumber(1) {
			t.Fatalf("grown readM = %v, want 1", got)
		}
	}
	icGks := L.ic.entries[((fn.Proto.icID<<4)^fn.Proto.icID^uint64(pcGks))&fieldICMask]
	if (icGks.data&icModeMask) != icModeStableSlot || (icGks.data&icGksShapeBit) == 0 || icGks.b != mTbl.record.shapeID {
		t.Fatalf("expected GKS to re-fuse onto grown shapeID %d, got %+v", mTbl.record.shapeID, icGks)
	}

	// 2. Monotonic adaptive demotion on recurring polymorphic WatchedAll Dict modules:
	//    fast re-learn at 16..128 (supports up to 8 phase shifts / hot reloads), then
	//    monotonically demotes at 144 to inline 1-hop StableSlot so no batch size resonates.
	L2 := NewState()
	defer L2.Close()
	noop := func(ls *LState) int { return 0 }
	modA := L2.RegisterModule("DictModA", map[string]LGFunction{"noop": noop}).(*LTable)
	modA.RawSetString("x", LNumber(10))
	modB := L2.RegisterModule("DictModB", map[string]LGFunction{"noop": noop}).(*LTable)
	modB.RawSetString("x", LNumber(20))
	if err := L2.DoString(`
		M = DictModA
		function altRead()
			return M.x
		end
	`); err != nil {
		t.Fatal(err)
	}
	fnAlt := L2.GetGlobal("altRead").(*LFunction)
	pcAlt, ok := findOpcodePC(fnAlt.Proto, OP_GETGLOBALKS)
	if !ok {
		t.Fatal("expected OP_GETGLOBALKS")
	}
	icAltIdx := ((fnAlt.Proto.icID << 4) ^ fnAlt.Proto.icID ^ uint64(pcAlt)) & fieldICMask
	idA := modA.icID
	// Prime onto modA (aux == 0).
	if got := callZeroArg(t, L2, fnAlt); got != LNumber(10) {
		t.Fatalf("prime altRead = %v, want 10", got)
	}
	if L2.ic.entries[icAltIdx].b != idA || L2.ic.aux[icAltIdx] != 0 {
		t.Fatalf("expected primed on idA=%d aux=0, got b=%d aux=%d", idA, L2.ic.entries[icAltIdx].b, L2.ic.aux[icAltIdx])
	}
	forceMismatch := func() (uint8, bool) {
		curB := L2.ic.entries[icAltIdx].b
		if curB == idA {
			L2.SetGlobal("M", modB)
			if got := callZeroArg(t, L2, fnAlt); got != LNumber(20) {
				t.Fatalf("mismatch B got %v, want 20", got)
			}
		} else {
			L2.SetGlobal("M", modA)
			if got := callZeroArg(t, L2, fnAlt); got != LNumber(10) {
				t.Fatalf("mismatch A got %v, want 10", got)
			}
		}
		return L2.ic.aux[icAltIdx], L2.ic.entries[icAltIdx].b != curB
	}
	// Mismatches 1..128: fast re-learn at multiples of 16 (16..128).
	for step := 1; step <= 128; step++ {
		aux, changed := forceMismatch()
		if int(aux) != step {
			t.Fatalf("step %d: aux = %d, want %d", step, aux, step)
		}
		wantChange := step%16 == 0
		if changed != wantChange {
			t.Fatalf("step %d: changed = %v, want %v", step, changed, wantChange)
		}
	}
	// Mismatches 129..143: no target change.
	for step := 129; step <= 143; step++ {
		aux, changed := forceMismatch()
		if int(aux) != step || changed {
			t.Fatalf("step %d: aux=%d changed=%v, want aux=%d changed=false", step, aux, changed, step)
		}
	}
	// Mismatch 144: monotonically demotes to inline 1-hop StableSlot (b == 0).
	if aux, changed := forceMismatch(); aux != 144 || !changed {
		t.Fatalf("demote at 144: aux=%d changed=%v, want aux=144 changed=true", aux, changed)
	}
	if ic := L2.ic.entries[icAltIdx]; (ic.data&icModeMask) != icModeStableSlot || ic.b != 0 {
		t.Fatalf("expected 1-hop StableSlot (b==0) after demotion, got %+v", ic)
	}
	// Subsequent 175-batch alternations stay stably in inline 1-hop without re-thrashing.
	for batch := 0; batch < 6; batch++ {
		cur, want := modA, LNumber(10)
		if batch%2 == 1 {
			cur, want = modB, LNumber(20)
		}
		L2.SetGlobal("M", cur)
		for i := 0; i < 175; i++ {
			if got := callZeroArg(t, L2, fnAlt); got != want {
				t.Fatalf("post-demote batch %d iter %d: got %v, want %v", batch, i, got, want)
			}
		}
	}
	if ic := L2.ic.entries[icAltIdx]; (ic.data&icModeMask) != icModeStableSlot || ic.b != 0 || L2.ic.aux[icAltIdx] != 144 {
		t.Fatalf("expected site to stay stably 1-hop after demotion, got ic=%+v aux=%d", ic, L2.ic.aux[icAltIdx])
	}

	// 2b. Recurring 2-way Shape polymorphism (including batch=192) demotes cleanly to
	//     1-hop StableSlot (b == 0) + paired 2-way Shape IC, preventing periodic resonance.
	L2b := NewState()
	defer L2b.Close()
	if err := L2b.DoString(`
		A = {x = 10, a = 1}
		B = {b = 1, x = 20}
		M = A
		function batchRead()
			return M.x
		end
	`); err != nil {
		t.Fatal(err)
	}
	fnBatch := L2b.GetGlobal("batchRead").(*LFunction)
	pcBatch, ok := findOpcodePC(fnBatch.Proto, OP_GETGLOBALKS)
	if !ok {
		t.Fatal("expected OP_GETGLOBALKS in batchRead")
	}
	icBatchIdx := ((fnBatch.Proto.icID << 4) ^ fnBatch.Proto.icID ^ uint64(pcBatch)) & fieldICMask
	tblA2 := L2b.GetGlobal("A").(*LTable)
	tblB2 := L2b.GetGlobal("B").(*LTable)
	for batch := 0; batch < 10; batch++ {
		cur := tblA2
		want := LNumber(10)
		if batch%2 == 1 {
			cur = tblB2
			want = LNumber(20)
		}
		L2b.SetGlobal("M", cur)
		for i := 0; i < 192; i++ {
			if got := callZeroArg(t, L2b, fnBatch); got != want {
				t.Fatalf("batch %d iter %d: got %v, want %v", batch, i, got, want)
			}
		}
	}
	icBatch := L2b.ic.entries[icBatchIdx]
	if (icBatch.data&icModeMask) != icModeStableSlot || icBatch.b != 0 {
		t.Fatalf("expected recurring 2-way Shape batch site to demote to 1-hop StableSlot (b==0), got %+v", icBatch)
	}
	icPair := L2b.ic.entries[((fnBatch.Proto.icID<<4)^fnBatch.Proto.icID^uint64(pcBatch+1))&fieldICMask]
	sidA2, sidB2 := tblA2.record.shapeID, tblB2.record.shapeID
	s0 := icPair.data & icSlotMask
	s1 := (icPair.data >> icSlot1Shift) & icSlotMask
	if icPair.protoID != fnBatch.Proto.icID || icPair.pc != uint32(pcBatch+1) ||
		(icPair.data&icModeMask) != icModeShape ||
		(icPair.data&(icWay0LowPrio|icWay1LowPrio)) != 0 ||
		s0 == icSlotMissing || s1 == icSlotMissing ||
		!((icPair.a == sidA2 && icPair.b == sidB2) || (icPair.a == sidB2 && icPair.b == sidA2)) {
		t.Fatalf("expected paired OP_GETTABLEKS to hold positive 2-way Shape IC covering (%d, %d), got %+v",
			sidA2, sidB2, icPair)
	}
	slotA, slotB := s0, s1
	if icPair.a == sidB2 {
		slotA, slotB = s1, s0
	}
	if tblA2.record.shape.keys[slotA] != "x" || tblB2.record.shape.keys[slotB] != "x" {
		t.Fatalf("paired 2-way Shape IC slots map to (%q, %q), want (\"x\", \"x\")",
			tblA2.record.shape.keys[slotA], tblB2.record.shape.keys[slotB])
	}

	// 3. Repeated shape growth (6x) recovers 2-hop fusion once stable.
	L3 := NewState()
	defer L3.Close()
	if err := L3.DoString(`
		M = {x = 1}
		function runGrow()
			return M.x
		end
	`); err != nil {
		t.Fatal(err)
	}
	fnGrow := L3.GetGlobal("runGrow").(*LFunction)
	pcGrow, ok := findOpcodePC(fnGrow.Proto, OP_GETGLOBALKS)
	if !ok {
		t.Fatal("expected OP_GETGLOBALKS in runGrow")
	}
	m3 := L3.GetGlobal("M").(*LTable)
	for _, k := range []string{"", "a", "b", "c", "d", "e", "f"} {
		if k != "" {
			setFieldLua(t, L3, m3, k, LNumber(1))
		}
		for i := 0; i < 250; i++ {
			if got := callZeroArg(t, L3, fnGrow); got != LNumber(1) {
				t.Fatalf("growth %q got %v, want 1", k, got)
			}
		}
	}
	icGrow := L3.ic.entries[((fnGrow.Proto.icID<<4)^fnGrow.Proto.icID^uint64(pcGrow))&fieldICMask]
	if (icGrow.data&icModeMask) != icModeStableSlot || (icGrow.data&icGksShapeBit) == 0 || icGrow.b != m3.record.shapeID {
		t.Fatalf("expected GKS to recover 2-hop fusion after 6x growth onto shapeID %d, got %+v", m3.record.shapeID, icGrow)
	}

	// 4. Missing-then-present, existing own-nil 2-hop, deleted-stay-nil, nil-then-restore,
	//    metatable fallback on own-nil, and WatchedAll Dict missing-then-present.
	L4 := NewState()
	defer L4.Close()
	if err := L4.DoString(`
		M = {}
		function readMissing() return M.x end

		N = {x = 1}
		function readRestore() return N.x end

		P = {x = 1, y = 0}
		P.x = nil
		function readPreNil() return P.x end

		Q = setmetatable({x = 1}, {__index = {x = 99}})
		function readMetaNil() return Q.x end

		function readMathLater() return math.later_fn end
	`); err != nil {
		t.Fatal(err)
	}
	// 4a. Structurally absent -> added -> directly promoted to 2-hop Shape on first post-add call.
	fnMiss := L4.GetGlobal("readMissing").(*LFunction)
	pcMiss, _ := findOpcodePC(fnMiss.Proto, OP_GETGLOBALKS)
	if got := callZeroArg(t, L4, fnMiss); got != LNil {
		t.Fatalf("readMissing nil = %v", got)
	}
	m4 := L4.GetGlobal("M").(*LTable)
	setFieldLua(t, L4, m4, "x", LNumber(42))
	if got := callZeroArg(t, L4, fnMiss); got != LNumber(42) {
		t.Fatalf("readMissing 42 = %v", got)
	}
	icMiss := L4.ic.entries[((fnMiss.Proto.icID<<4)^fnMiss.Proto.icID^uint64(pcMiss))&fieldICMask]
	if (icMiss.data&icModeMask) != icModeStableSlot || (icMiss.data&icGksShapeBit) == 0 || icMiss.b != m4.record.shapeID {
		t.Fatalf("expected MissingThenPresent to promote directly to 2-hop Shape %d, got %+v", m4.record.shapeID, icMiss)
	}

	// 4b. Fused -> deleted -> stays nil (zero mismatches, stays 2-hop!) -> restored.
	fnRest := L4.GetGlobal("readRestore").(*LFunction)
	pcRest, _ := findOpcodePC(fnRest.Proto, OP_GETGLOBALKS)
	icRestIdx := ((fnRest.Proto.icID << 4) ^ fnRest.Proto.icID ^ uint64(pcRest)) & fieldICMask
	if got := callZeroArg(t, L4, fnRest); got != LNumber(1) {
		t.Fatalf("readRestore 1 = %v", got)
	}
	n4 := L4.GetGlobal("N").(*LTable)
	setFieldLua(t, L4, n4, "x", LNil)
	for i := 0; i < 50; i++ {
		if got := callZeroArg(t, L4, fnRest); got != LNil {
			t.Fatalf("readRestore nil = %v", got)
		}
	}
	if L4.ic.aux[icRestIdx] != 0 || L4.ic.entries[icRestIdx].b != n4.record.shapeID {
		t.Fatalf("deleted metatable-free Shape own-nil must hit 2-hop inline (aux=0), got aux=%d ic=%+v", L4.ic.aux[icRestIdx], L4.ic.entries[icRestIdx])
	}
	setFieldLua(t, L4, n4, "x", LNumber(7))
	if got := callZeroArg(t, L4, fnRest); got != LNumber(7) {
		t.Fatalf("readRestore 7 = %v", got)
	}

	// 4c. Pre-existing own-nil slot (no metatable) fuses immediately to 2-hop Shape.
	fnPreNil := L4.GetGlobal("readPreNil").(*LFunction)
	pcPreNil, _ := findOpcodePC(fnPreNil.Proto, OP_GETGLOBALKS)
	p4 := L4.GetGlobal("P").(*LTable)
	if got := callZeroArg(t, L4, fnPreNil); got != LNil {
		t.Fatalf("readPreNil nil = %v", got)
	}
	icPre := L4.ic.entries[((fnPreNil.Proto.icID<<4)^fnPreNil.Proto.icID^uint64(pcPreNil))&fieldICMask]
	if (icPre.data&icModeMask) != icModeStableSlot || (icPre.data&icGksShapeBit) == 0 || icPre.b != p4.record.shapeID {
		t.Fatalf("expected pre-existing own-nil Shape to fuse to 2-hop %d, got %+v", p4.record.shapeID, icPre)
	}
	setFieldLua(t, L4, p4, "x", LNumber(55))
	if got := callZeroArg(t, L4, fnPreNil); got != LNumber(55) {
		t.Fatalf("readPreNil 55 = %v", got)
	}

	// 4d. Own-nil WITH metatable must still invoke __index (never return nil).
	fnMeta := L4.GetGlobal("readMetaNil").(*LFunction)
	if got := callZeroArg(t, L4, fnMeta); got != LNumber(1) {
		t.Fatalf("readMetaNil 1 = %v", got)
	}
	setFieldLua(t, L4, L4.GetGlobal("Q").(*LTable), "x", LNil)
	if got := callZeroArg(t, L4, fnMeta); got != LNumber(99) {
		t.Fatalf("readMetaNil after delete = %v, want 99 via __index", got)
	}

	// 4e. WatchedAll Dict missing-then-present promotes directly to 2-hop Dict.
	fnMath := L4.GetGlobal("readMathLater").(*LFunction)
	pcMath, _ := findOpcodePC(fnMath.Proto, OP_GETGLOBALKS)
	if got := callZeroArg(t, L4, fnMath); got != LNil {
		t.Fatalf("readMathLater nil = %v", got)
	}
	mathTbl := L4.GetGlobal("math").(*LTable)
	mathTbl.RawSetString("later_fn", LNumber(123))
	if got := callZeroArg(t, L4, fnMath); got != LNumber(123) {
		t.Fatalf("readMathLater 123 = %v", got)
	}
	icMath := L4.ic.entries[((fnMath.Proto.icID<<4)^fnMath.Proto.icID^uint64(pcMath))&fieldICMask]
	if (icMath.data&icModeMask) != icModeStableSlot || (icMath.data&icGksShapeBit) != 0 || icMath.b != mathTbl.icID {
		t.Fatalf("expected WatchedAll Dict missing-then-present to promote to 2-hop Dict %d, got %+v", mathTbl.icID, icMath)
	}

	// 5. Mixed Shape + Ordinary Dict alternation must NOT destructively clear gksIC.protoID.
	L5 := NewState()
	defer L5.Close()
	if err := L5.DoString(`
		SA = {x = 1}
		DB = {x = 3, [false] = 2}
		M = SA
		function readMix() return M.x end
	`); err != nil {
		t.Fatal(err)
	}
	fnMix := L5.GetGlobal("readMix").(*LFunction)
	pcMix, _ := findOpcodePC(fnMix.Proto, OP_GETGLOBALKS)
	icMixIdx := ((fnMix.Proto.icID << 4) ^ fnMix.Proto.icID ^ uint64(pcMix)) & fieldICMask
	sa := L5.GetGlobal("SA").(*LTable)
	db := L5.GetGlobal("DB").(*LTable)
	for i := 0; i < 400; i++ {
		if i%2 == 0 {
			L5.SetGlobal("M", sa)
			if got := callZeroArg(t, L5, fnMix); got != LNumber(1) {
				t.Fatalf("mix A got %v", got)
			}
		} else {
			L5.SetGlobal("M", db)
			if got := callZeroArg(t, L5, fnMix); got != LNumber(3) {
				t.Fatalf("mix B got %v", got)
			}
		}
		if L5.ic.entries[icMixIdx].protoID != fnMix.Proto.icID {
			t.Fatalf("iter %d: mixed Shape+Dict destructively cleared GKS IC: %+v", i, L5.ic.entries[icMixIdx])
		}
	}
}

func TestGlobalFieldOpenLibsSharedTableNotArmed(t *testing.T) {
	// Case 1: External shared read-only table pre-placed into _G.math while _LOADED.math
	// is diverted to a separate local table during OpenLibs must NOT be mutated.
	shared1 := newLTable(0, 4)
	shared1.RawSetString("custom", LNumber(99))
	ver1, flags1 := shared1.ver, shared1.flags

	L := NewState(Options{SkipOpenLibs: true})
	defer L.Close()
	L.G.Global.RawSetString("math", shared1)
	diverted := false
	gMt := L.NewTable()
	gMt.RawSetString("__newindex", L.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if !diverted && k == LString("_VERSION") {
			if loaded, ok := ls.G.Registry.RawGetString("_LOADED").(*LTable); ok {
				loaded.RawSetString("math", ls.NewTable())
				diverted = true
			}
		}
		return 0
	}))
	L.SetMetatable(L.G.Global, gMt)
	L.OpenLibs()
	if !diverted {
		t.Fatalf("expected _LOADED.math diversion hook to trigger")
	}
	if shared1.ver != ver1 || shared1.flags != flags1 {
		t.Fatalf("case 1: OpenLibs mutated shared _G.math: ver %d->%d flags %d->%d", ver1, shared1.ver, flags1, shared1.flags)
	}
	if _, _, watched, hit := L.G.Global.rawGetStringHashWatchIC("_G", hashString("_G")); !hit || watched {
		t.Fatalf("expected _G binding to remain unwatched, hit=%v watched=%v", hit, watched)
	}

	// Case 2: _LOADED.__newindex hook replaces BOTH _G.table and _LOADED.table with an
	// external shared table during OpenTable; OpenLibs must NOT arm the replacement table.
	shared2 := newLTable(0, 4)
	shared2.RawSetString("custom", LNumber(77))
	ver2, flags2 := shared2.ver, shared2.flags

	L2 := NewState(Options{SkipOpenLibs: true})
	defer L2.Close()
	swapped := false
	gMt2 := L2.NewTable()
	gMt2.RawSetString("__newindex", L2.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if !swapped && k == LString("_VERSION") {
			if loaded, ok := ls.G.Registry.RawGetString("_LOADED").(*LTable); ok {
				lMt := ls.NewTable()
				lMt.RawSetString("__newindex", ls.NewFunction(func(ls2 *LState) int {
					ltb := ls2.CheckTable(1)
					lk := ls2.Get(2)
					lv := ls2.Get(3)
					if lk == LString("table") {
						swapped = true
						ltb.RawSet(lk, shared2)
						ls2.G.Global.RawSetString("table", shared2)
						return 0
					}
					ltb.RawSet(lk, lv)
					return 0
				}))
				ls.SetMetatable(loaded, lMt)
			}
		}
		return 0
	}))
	L2.SetMetatable(L2.G.Global, gMt2)
	L2.OpenLibs()
	if !swapped {
		t.Fatalf("expected _LOADED.__newindex table swap hook to trigger")
	}
	if shared2.ver != ver2 || shared2.flags != flags2 {
		t.Fatalf("case 2: OpenLibs mutated swapped shared table: ver %d->%d flags %d->%d", ver2, shared2.ver, flags2, shared2.flags)
	}

	// Case 3: RegisterModule before OpenLibs must NOT auto-watch _G or package bindings.
	L3 := NewState(Options{SkipOpenLibs: true})
	defer L3.Close()
	L3.RegisterModule("PreMod", map[string]LGFunction{
		"f": func(ls *LState) int { return 0 },
	})
	L3.OpenLibs()
	for _, excluded := range []string{"_G", "package"} {
		if _, _, watched, hit := L3.G.Global.rawGetStringHashWatchIC(excluded, hashString(excluded)); !hit || watched {
			t.Fatalf("case 3: %q must remain unwatched after RegisterModule+OpenLibs, hit=%v watched=%v", excluded, hit, watched)
		}
	}

	// Case 4: _G.__newindex injects an external shared table into BOTH _G.table and
	// _LOADED.table during OpenBase (before OpenTable runs); OpenLibs must NOT arm it.
	shared4 := newLTable(0, 4)
	shared4.RawSetString("custom", LNumber(55))
	ver4, flags4 := shared4.ver, shared4.flags

	L4 := NewState(Options{SkipOpenLibs: true})
	defer L4.Close()
	injected := false
	gMt4 := L4.NewTable()
	gMt4.RawSetString("__newindex", L4.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if !injected && k == LString("_VERSION") {
			if loaded, ok := ls.G.Registry.RawGetString("_LOADED").(*LTable); ok {
				injected = true
				ls.G.Global.RawSetString("table", shared4)
				loaded.RawSetString("table", shared4)
			}
		}
		return 0
	}))
	L4.SetMetatable(L4.G.Global, gMt4)
	L4.OpenLibs()
	if !injected {
		t.Fatalf("case 4: expected mid-OpenLibs injection hook to trigger")
	}
	if shared4.ver != ver4 || shared4.flags != flags4 {
		t.Fatalf("case 4: OpenLibs mutated mid-init injected shared table: ver %d->%d flags %d->%d",
			ver4, shared4.ver, flags4, shared4.flags)
	}

	// Case 5: Replacing ls.G.Global via Replace(GlobalsIndex, sharedGlobal) during OpenLibs
	// must NOT arm keys on the replacement external global table.
	sharedGlobal := newLTable(0, 4)
	sharedGlobal.RawSetString("type", LNumber(77))
	ver5, flags5 := sharedGlobal.ver, sharedGlobal.flags

	L5 := NewState(Options{SkipOpenLibs: true})
	defer L5.Close()
	replacedGlobal := false
	gMt5 := L5.NewTable()
	gMt5.RawSetString("__newindex", L5.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if !replacedGlobal && k == LString("_VERSION") {
			if loaded, ok := ls.G.Registry.RawGetString("_LOADED").(*LTable); ok {
				lMt := ls.NewTable()
				lMt.RawSetString("__newindex", ls.NewFunction(func(ls2 *LState) int {
					ltb := ls2.CheckTable(1)
					lk := ls2.Get(2)
					lv := ls2.Get(3)
					ltb.RawSet(lk, lv)
					if lk == LString("coroutine") {
						replacedGlobal = true
						ls2.Replace(GlobalsIndex, sharedGlobal)
					}
					return 0
				}))
				ls.SetMetatable(loaded, lMt)
			}
		}
		return 0
	}))
	L5.SetMetatable(L5.G.Global, gMt5)
	L5.OpenLibs()
	if !replacedGlobal {
		t.Fatalf("case 5: expected GlobalsIndex replacement hook to trigger")
	}
	if sharedGlobal.ver != ver5 || sharedGlobal.flags != flags5 {
		t.Fatalf("case 5: OpenLibs mutated replacement external global table: ver %d->%d flags %d->%d",
			ver5, sharedGlobal.ver, flags5, sharedGlobal.flags)
	}

	// Case 6: Custom RegisterModule called inside _G.__newindex during VM A's OpenLibs must
	// not leave any transient flag on the returned table; injecting that table into VM B's
	// _G.table and _LOADED.table during VM B's OpenLibs must not mutate its ver or flags.
	L6a := NewState(Options{SkipOpenLibs: true})
	defer L6a.Close()
	var pluginMod *LTable
	gMt6a := L6a.NewTable()
	gMt6a.RawSetString("__newindex", L6a.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if pluginMod == nil && k == LString("_VERSION") {
			pluginMod = ls.RegisterModule("Plugin", map[string]LGFunction{
				"ping": func(ls2 *LState) int { return 0 },
			}).(*LTable)
		}
		return 0
	}))
	L6a.SetMetatable(L6a.G.Global, gMt6a)
	L6a.OpenLibs()
	if pluginMod == nil {
		t.Fatalf("case 6: expected Plugin module to be registered during VM A OpenLibs")
	}
	if (pluginMod.flags & tableFlagWatchedMask) != 0 {
		t.Fatalf("case 6: custom Plugin registered during OpenLibs has unexpected watched flags=%d", pluginMod.flags)
	}
	ver6, flags6 := pluginMod.ver, pluginMod.flags

	L6b := NewState(Options{SkipOpenLibs: true})
	defer L6b.Close()
	injected6 := false
	gMt6b := L6b.NewTable()
	gMt6b.RawSetString("__newindex", L6b.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if !injected6 && k == LString("_VERSION") {
			if loaded, ok := ls.G.Registry.RawGetString("_LOADED").(*LTable); ok {
				injected6 = true
				ls.G.Global.RawSetString("table", pluginMod)
				loaded.RawSetString("table", pluginMod)
			}
		}
		return 0
	}))
	L6b.SetMetatable(L6b.G.Global, gMt6b)
	L6b.OpenLibs()
	if !injected6 {
		t.Fatalf("case 6: expected VM B injection hook to trigger")
	}
	if pluginMod.ver != ver6 || pluginMod.flags != flags6 {
		t.Fatalf("case 6: VM B OpenLibs mutated VM A Plugin table: ver %d->%d flags %d->%d",
			ver6, pluginMod.ver, flags6, pluginMod.flags)
	}

	// Case 7: If VM A's OpenLibs aborts mid-way after creating table (error in OpenIo),
	// openLibsCreated must be cleared on unwind and the partially initialized table must carry
	// no transient watch state; injecting it into VM B's OpenLibs must not mutate it.
	L7a := NewState(Options{SkipOpenLibs: true})
	defer L7a.Close()
	aborted := false
	gMt7a := L7a.NewTable()
	gMt7a.RawSetString("__newindex", L7a.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if !aborted && k == LString("_VERSION") {
			if loaded, ok := ls.G.Registry.RawGetString("_LOADED").(*LTable); ok {
				lMt := ls.NewTable()
				lMt.RawSetString("__newindex", ls.NewFunction(func(ls2 *LState) int {
					ltb := ls2.CheckTable(1)
					lk := ls2.Get(2)
					lv := ls2.Get(3)
					if lk == LString("io") {
						aborted = true
						ls2.RaiseError("abort OpenLibs on io")
					}
					ltb.RawSet(lk, lv)
					return 0
				}))
				ls.SetMetatable(loaded, lMt)
			}
		}
		return 0
	}))
	L7a.SetMetatable(L7a.G.Global, gMt7a)
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		L7a.OpenLibs()
	}()
	if !aborted || recovered == nil {
		t.Fatalf("case 7: expected OpenLibs to abort with panic/error, aborted=%v recovered=%v", aborted, recovered)
	}
	if L7a.G.inOpenLibs {
		t.Fatalf("case 7: inOpenLibs was not reset after OpenLibs unwind")
	}
	for i, entry := range L7a.G.openLibsCreated {
		if entry != nil {
			t.Fatalf("case 7: openLibsCreated[%d] was not cleared after OpenLibs unwind", i)
		}
	}
	abortedTbl, ok := L7a.G.Global.RawGetString("table").(*LTable)
	if !ok {
		t.Fatalf("case 7: expected table library to exist before io abort")
	}
	if (abortedTbl.flags & tableFlagWatchedMask) != 0 {
		t.Fatalf("case 7: aborted table library has unexpected watched flags=%d", abortedTbl.flags)
	}
	ver7, flags7 := abortedTbl.ver, abortedTbl.flags

	L7b := NewState(Options{SkipOpenLibs: true})
	defer L7b.Close()
	injected7 := false
	gMt7b := L7b.NewTable()
	gMt7b.RawSetString("__newindex", L7b.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if !injected7 && k == LString("_VERSION") {
			if loaded, ok := ls.G.Registry.RawGetString("_LOADED").(*LTable); ok {
				injected7 = true
				ls.G.Global.RawSetString("table", abortedTbl)
				loaded.RawSetString("table", abortedTbl)
			}
		}
		return 0
	}))
	L7b.SetMetatable(L7b.G.Global, gMt7b)
	L7b.OpenLibs()
	if !injected7 {
		t.Fatalf("case 7: expected VM B injection hook to trigger")
	}
	if abortedTbl.ver != ver7 || abortedTbl.flags != flags7 {
		t.Fatalf("case 7: VM B OpenLibs mutated aborted VM A table: ver %d->%d flags %d->%d",
			ver7, abortedTbl.ver, flags7, abortedTbl.flags)
	}

	// Case 8: Reentering OpenLibs from a child coroutine sharing Global must not clear
	// the outer OpenLibs candidate table list; all 8 stdlib modules must be armed.
	L8 := NewState(Options{SkipOpenLibs: true})
	defer L8.Close()
	coroReentered := false
	gMt8 := L8.NewTable()
	gMt8.RawSetString("__newindex", L8.NewFunction(func(ls *LState) int {
		tb := ls.CheckTable(1)
		k := ls.Get(2)
		v := ls.Get(3)
		tb.RawSet(k, v)
		if !coroReentered && k == LString("_VERSION") {
			if loaded, ok := ls.G.Registry.RawGetString("_LOADED").(*LTable); ok {
				lMt := ls.NewTable()
				lMt.RawSetString("__newindex", ls.NewFunction(func(ls2 *LState) int {
					ltb := ls2.CheckTable(1)
					lk := ls2.Get(2)
					lv := ls2.Get(3)
					ltb.RawSet(lk, lv)
					if !coroReentered && lk == LString("io") {
						coroReentered = true
						th, _ := ls2.NewThread()
						th.OpenLibs()
					}
					return 0
				}))
				ls.SetMetatable(loaded, lMt)
			}
		}
		return 0
	}))
	L8.SetMetatable(L8.G.Global, gMt8)
	L8.OpenLibs()
	if !coroReentered {
		t.Fatalf("case 8: expected child coroutine reentrant OpenLibs hook to trigger")
	}
	if L8.G.inOpenLibs {
		t.Fatalf("case 8: Global.inOpenLibs leaked true after child coroutine reentrancy")
	}
	for _, modName := range stdlibWatchedModules {
		mod, ok := L8.G.Global.RawGetString(modName).(*LTable)
		if !ok {
			t.Fatalf("case 8: missing stdlib module %q", modName)
		}
		if (mod.flags & tableFlagWatchedAll) == 0 {
			t.Fatalf("case 8: stdlib module %q lost tableFlagWatchedAll after child coroutine OpenLibs (flags=%d)", modName, mod.flags)
		}
	}

	// Case 9: Explicit RegisterModule("_G", ...) before OpenLibs must respect the _G exclusion.
	L9 := NewState(Options{SkipOpenLibs: true})
	defer L9.Close()
	L9.RegisterModule("_G", map[string]LGFunction{
		"foo": func(ls *LState) int { return 0 },
	})
	if _, _, watched, hit := L9.G.Global.rawGetStringHashWatchIC("_G", hashString("_G")); !hit || watched {
		t.Fatalf("case 9: _G must remain unwatched after RegisterModule(\"_G\"), hit=%v watched=%v", hit, watched)
	}
	L9.OpenLibs()
	if _, _, watched, hit := L9.G.Global.rawGetStringHashWatchIC("_G", hashString("_G")); !hit || watched {
		t.Fatalf("case 9: _G must remain unwatched after OpenLibs, hit=%v watched=%v", hit, watched)
	}
}

func TestGlobalFieldSameCapacityRehashSemantic(t *testing.T) {
	// Deterministic capacity-4 collision keys:
	// hashString("a") & 3 == 1, hashString("d") & 3 == 1, hashString("b") & 3 == 0, hashString("x") & 3 == 3.
	if (hashString("a")&3) != 1 || (hashString("d")&3) != 1 || (hashString("b")&3) != 0 || (hashString("x")&3) != 3 {
		t.Skip("hashString slot distribution changed")
	}

	// Case A: d stays at slot 1 after same-capacity rehash.
	tA := newLTable(0, 0)
	tA.RawSetString("d", LNumber(10))
	tA.RawSetString("a", LNumber(1))
	tA.RawSetString("b", LNumber(2))
	tA.RawSetString("a", LNil)
	tA.RawSetString("b", LNil)
	tA.RawSetString("x", LNumber(3))
	if got := tA.RawGetString("d"); got != LNumber(10) {
		t.Fatalf("case A d = %v, want 10", got)
	}

	// Case B: d starts collided at slot 2, moves to slot 1 after same-capacity rehash.
	tB := newLTable(0, 0)
	tB.RawSetString("a", LNumber(1))
	tB.RawSetString("d", LNumber(20))
	tB.RawSetString("b", LNumber(2))
	tB.RawSetString("a", LNil)
	tB.RawSetString("b", LNil)
	tB.RawSetString("x", LNumber(3))
	if got := tB.RawGetString("d"); got != LNumber(20) {
		t.Fatalf("case B d = %v, want 20", got)
	}
}

func TestGlobalFieldConcurrentReadOnlyShare(t *testing.T) {
	// 1. Ordinary unwatched Dictionary table shared read-only.
	sharedDict := newLTable(0, 4)
	sharedDict.RawSetString("factor", LNumber(3))
	sharedDict.RawSetString("offset", LNumber(7))

	// 2. Armed WatchedAll Dictionary module shared read-only across VMs (2-hop Dict GKS).
	initL := NewState()
	armedDict := initL.RegisterModule("ArmedShared", map[string]LGFunction{
		"add": func(L *LState) int { L.Push(LNumber(L.CheckNumber(1) + 5)); return 1 },
	}).(*LTable)
	if (armedDict.flags & tableFlagWatchedAll) == 0 {
		initL.Close()
		t.Fatalf("expected RegisterModule table to have tableFlagWatchedAll")
	}
	// 3. Shape-backed table shared read-only across VMs (2-hop Shape GKS).
	if err := initL.DoString(`ShapeShared = {factor = 2, offset = 11}`); err != nil {
		initL.Close()
		t.Fatal(err)
	}
	sharedShape := initL.GetGlobal("ShapeShared").(*LTable)
	if sharedShape.record == nil {
		initL.Close()
		t.Fatalf("expected ShapeShared to be Shape-backed")
	}
	initL.Close()

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			L := NewState()
			defer L.Close()
			L.SetGlobal("SharedMod", sharedDict)
			L.SetGlobal("ArmedMod", armedDict)
			L.SetGlobal("ShapeMod", sharedShape)
			if id%2 == 0 {
				if err := L.DoString(`
					local orig = math.abs
					math.abs = function(x) return orig(x) + 1 end
				`); err != nil {
					errs <- err
					return
				}
			}
			if err := L.DoString(`
				local s = 0
				for i = 1, 2000 do
					if i % 10 == 0 then
						local_churn = i
						local_churn = nil
					end
					s = s + SharedMod.factor * math.abs(-i) + SharedMod.offset
					s = s + ArmedMod.add(i) + ShapeMod.factor * i + ShapeMod.offset
				end
				result = s
			`); err != nil {
				errs <- err
				return
			}
			sumI := float64(2000 * 2001 / 2)
			want := sumI*3 + 2000*7 + (sumI + 2000*5) + sumI*2 + 2000*11
			if id%2 == 0 {
				want += 2000 * 3
			}
			if got := float64(L.GetGlobal("result").(LNumber)); got != want {
				errs <- fmt.Errorf("goroutine %d: got %v, want %v", id, got, want)
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestGlobalFieldConflictPairedHistory(t *testing.T) {
	L := NewState()
	defer L.Close()
	buildSrc := func(pads int) string {
		var sb strings.Builder
		sb.WriteString(`
			local a, b = math, table
			a.x = 1
			b.x = 2
			M = a
			function runConflict(outer)
				local z = false
				local s = 0
				for batch = 1, outer do
					local temp = type
					if z then
		`)
		for i := 0; i < pads; i++ {
			sb.WriteString("s = s + 1\n")
		}
		sb.WriteString(`
					end
					for i = 1, 8 do
						M = a
						for j = 1, 16 do
							s = s + M.x
						end
						a, b = b, a
					end
				end
				return s
			end
		`)
		return sb.String()
	}
	var fn *LFunction
	var pcGks int
	found256 := false
	for pads := 230; pads <= 260; pads++ {
		if err := L.DoString(buildSrc(pads)); err != nil {
			t.Fatal(err)
		}
		fn = L.GetGlobal("runConflict").(*LFunction)
		pcGet, ok1 := findOpcodePC(fn.Proto, OP_GETGLOBAL)
		pcG, ok2 := findOpcodePC(fn.Proto, OP_GETGLOBALKS)
		if ok1 && ok2 && (pcG-pcGet) == fieldICSize {
			pcGks = pcG
			found256 = true
			break
		}
	}
	if !found256 {
		t.Fatal("failed to construct exact 256-PC IC bucket collision between OP_GETGLOBAL and OP_GETGLOBALKS")
	}
	if err := L.CallByParam(P{Fn: fn, NRet: 1, Protect: true}, LNumber(4)); err != nil {
		t.Fatal(err)
	}
	got := L.Get(-1)
	L.Pop(1)
	want := LNumber(4 * 4 * 16 * (1 + 2))
	if got != want {
		t.Fatalf("runConflict(4) = %v, want %v", got, want)
	}
	icIdx := ((fn.Proto.icID << 4) ^ fn.Proto.icID ^ uint64(pcGks)) & fieldICMask
	ic := L.ic.entries[icIdx]
	if ic.protoID != fn.Proto.icID || ic.pc != uint32(pcGks) ||
		(ic.data&icModeMask) != icModeStableSlot || ic.b != 0 || L.ic.aux[icIdx] < gksDemoteThreshold {
		t.Fatalf("expected evicted polymorphic GKS site to demote via paired IC history to 1-hop StableSlot (b==0, aux>=%d), got ic=%+v aux=%d",
			gksDemoteThreshold, ic, L.ic.aux[icIdx])
	}
}

// --- Global & Fused Field Access Benchmarks ---

func BenchmarkVM_MathCallsGlobal(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 5000 do
				local x = i * 0.5
				s = s + math.floor(x) + math.abs(-x) + math.sqrt(x) + math.min(x, 100) + math.max(x, 50)
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_MathCallsGlobalChurn(b *testing.B) {
	for _, freq := range []int{1, 10, 100, 1000} {
		b.Run(fmt.Sprintf("Every%d", freq), func(b *testing.B) {
			runBenchLua(b, fmt.Sprintf(`
				function run()
					local s = 0
					for i = 1, 5000 do
						if i %% %d == 0 then
							other_tmp = i
							other_tmp = nil
						end
						s = s + math.abs(-i) + math.floor(i * 0.5) + math.min(i, 100) + math.max(i, 50) + math.sqrt(i)
					end
					return s
				end
			`, freq), nil)
		})
	}
}

func BenchmarkVM_BuiltinStable(b *testing.B) {
	runBenchLua(b, `
		local t = {a = 1}
		function run()
			local s = 0
			for i = 1, 5000 do
				if type(i) == "number" then s = s + 1 end
				s = s + rawget(t, "a") + select("#", i, 1)
				if tonumber(i) == i then s = s + 1 end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_BuiltinChurn(b *testing.B) {
	for _, freq := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("Every%d", freq), func(b *testing.B) {
			runBenchLua(b, fmt.Sprintf(`
				function run()
					local s = 0
					for i = 1, 5000 do
						if i %% %d == 0 then
							other_tmp = i
							other_tmp = nil
						end
						if type(i) == "number" then s = s + 1 end
						if type(i) == "number" then s = s + 1 end
						if type(i) == "number" then s = s + 1 end
						if type(i) == "number" then s = s + 1 end
						if type(i) == "number" then s = s + 1 end
					end
					return s
				end
			`, freq), nil)
		})
	}
}

func BenchmarkVM_ModuleShape(b *testing.B) {
	runBenchLua(b, `
		MyMod = {
			FACTOR = 1.5,
			step = function(x) return x + 1 end,
		}
		function run()
			local s = 0
			for i = 1, 5000 do
				s = s + MyMod.step(i) * MyMod.FACTOR
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ModuleDict(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 5000 do
				s = s + GoMod.inc(i) + GoMod.dec(i)
			end
			return s
		end
	`, func(L *LState) {
		L.RegisterModule("GoMod", map[string]LGFunction{
			"inc": func(L *LState) int { L.Push(LNumber(L.CheckNumber(1) + 1)); return 1 },
			"dec": func(L *LState) int { L.Push(LNumber(L.CheckNumber(1) - 1)); return 1 },
		})
	})
}

func BenchmarkVM_ModuleProtoMethod(b *testing.B) {
	runBenchLua(b, `
		local proto = {}
		proto.__index = proto
		function proto.step(x) return x + 1 end
		ProtoMod = setmetatable({id = 1}, proto)
		function run()
			local s = 0
			for i = 1, 5000 do
				s = s + ProtoMod.step(i)
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ModuleMissing(b *testing.B) {
	runBenchLua(b, `
		Config = {x = 1, y = 2}
		function run()
			local s = 0
			for i = 1, 5000 do
				if Config.debugMode then
					s = s + 1
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_ModuleShapeEnv(b *testing.B) {
	runBenchLua(b, `
		local obj = { FACTOR = 2.0, step = function(x) return x + 1 end }
		function run()
			local s = 0
			for i = 1, 5000 do
				s = s + MyMod.step(i) * MyMod.FACTOR
			end
			return s
		end
		setfenv(run, {MyMod = obj})
	`, nil)
}

func BenchmarkVM_GlobalICConflict(b *testing.B) {
	// Construct two math.abs sites whose PCs differ by exactly 256 so they collide on the exact same IC bucket.
	// Each `s = s + math.abs(-i)` is 5 words and each `p = p + 1` is 1 word; 251 padding adds give exact delta 256.
	var sb strings.Builder
	sb.WriteString("function run()\n  local s, p = 0, 0\n  for i = 1, 2000 do\n")
	sb.WriteString("    s = s + math.abs(-i)\n")
	for k := 0; k < 251; k++ {
		sb.WriteString("    p = p + 1\n")
	}
	sb.WriteString("    s = s + math.abs(-i)\n")
	sb.WriteString("  end\n  return s + p\nend\n")
	runBenchLua(b, sb.String(), nil)
}

func BenchmarkVM_ShortCoroutineGlobal(b *testing.B) {
	runBenchLua(b, `
		local function worker(x)
			return math.abs(x)
		end
		function run()
			local s = 0
			for i = 1, 200 do
				local co = coroutine.create(worker)
				local _, v = coroutine.resume(co, -i)
				s = s + v
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_NewStateOpenLibs(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		L := NewState()
		L.Close()
	}
}

func BenchmarkVM_NewStateInvalidation(b *testing.B) {
	L, fn := benchLuaFunc(b, `
		function run()
			local s = 0
			for i = 1, 2000 do
				s = s + math.abs(-i) + math.sqrt(i)
			end
			return s
		end
	`, nil)
	defer L.Close()

	// Independent VM performs repeated real watched-module invalidations without unbounded heap growth.
	other := NewState()
	noop := func(L *LState) int { return 0 }
	const poolSize = 256
	mods := make([]*LTable, poolSize)
	refill := func() {
		for j := 0; j < poolSize; j++ {
			mods[j] = other.RegisterModule(fmt.Sprintf("InvMod_%d", j), map[string]LGFunction{"f": noop}).(*LTable)
		}
	}
	refill()
	defer func() {
		if other != nil {
			other.Close()
		}
	}()
	modIdx := 0

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%16 == 0 {
			m := mods[modIdx]
			m.RawSetString("f", LNil)
			modIdx++
			if modIdx == poolSize {
				b.StopTimer()
				other.Close()
				other = NewState()
				refill()
				modIdx = 0
				b.StartTimer()
			}
		}
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksShapeAlternating2(b *testing.B) {
	L, fn := benchLuaFunc(b, `
		local a = {x = 1, y = 2}
		local b = {y = 3, x = 1}
		M = a
		function run()
			local s = 0
			for i = 1, 10000 do
				M = a
				s = s + M.x
				a, b = b, a
			end
			return s
		end
	`, nil)
	defer L.Close()
	pcGks, ok := findOpcodePC(fn.Proto, OP_GETGLOBALKS)
	if !ok {
		b.Fatal("expected OP_GETGLOBALKS in GksShapeAlternating2")
	}
	icGks := L.ic.entries[((fn.Proto.icID<<4)^fn.Proto.icID^uint64(pcGks))&fieldICMask]
	if (icGks.data&icModeMask) != icModeStableSlot || icGks.b != 0 {
		b.Fatalf("expected recurring 2-way Shape GKS IC to demote to 1-hop StableSlot (b==0), got %+v", icGks)
	}
	icPair := L.ic.entries[((fn.Proto.icID<<4)^fn.Proto.icID^uint64(pcGks+1))&fieldICMask]
	if (icPair.data & icModeMask) != icModeShape {
		b.Fatalf("expected paired OP_GETTABLEKS to hold 2-way Shape IC, got %+v", icPair)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksModuleIdentityAlternating(b *testing.B) {
	L, fn := benchLuaFunc(b, `
		local a, b = ModA, ModB
		M = a
		function run()
			local s = 0
			for i = 1, 10000 do
				M = a
				s = s + M.val(i)
				a, b = b, a
			end
			return s
		end
	`, func(L *LState) {
		L.RegisterModule("ModA", map[string]LGFunction{
			"val": func(L *LState) int { L.Push(LNumber(L.CheckNumber(1) + 1)); return 1 },
		})
		L.RegisterModule("ModB", map[string]LGFunction{
			"val": func(L *LState) int { L.Push(LNumber(L.CheckNumber(1) + 2)); return 1 },
		})
	})
	defer L.Close()
	pcGks, ok := findOpcodePC(fn.Proto, OP_GETGLOBALKS)
	if !ok {
		b.Fatal("expected OP_GETGLOBALKS in GksModuleIdentityAlternating")
	}
	icGks := L.ic.entries[((fn.Proto.icID<<4)^fn.Proto.icID^uint64(pcGks))&fieldICMask]
	if (icGks.data&icModeMask) != icModeStableSlot || icGks.b != 0 {
		b.Fatalf("expected recurring alternating Dict GKS IC to demote to 1-hop StableSlot (b==0), got %+v", icGks)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksSamePCDictAlternating(b *testing.B) {
	runBenchLua(b, `
		local a, b = ModA, ModB
		M = a
		function run()
			local s = 0
			for i = 1, 10000 do
				M = a
				s = s + M.val
				a, b = b, a
			end
			return s
		end
	`, func(L *LState) {
		noop := func(L *LState) int { return 0 }
		ma := L.RegisterModule("ModA", map[string]LGFunction{"noop": noop}).(*LTable)
		ma.RawSetString("val", LNumber(1))
		mb := L.RegisterModule("ModB", map[string]LGFunction{"noop": noop}).(*LTable)
		mb.RawSetString("val", LNumber(2))
	})
}

func BenchmarkVM_GksOrdinaryDictModule(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + PlainMod.x
			end
			return s
		end
	`, func(L *LState) {
		mod := L.NewTable()
		mod.RawSetString("x", LNumber(1))
		mod.RawSetString("y", LNumber(2))
		L.SetGlobal("PlainMod", mod)
	})
}

func BenchmarkVM_GksAfterAutoWatchDisabled(b *testing.B) {
	runBenchLua(b, `
		Temp = {}
		Temp = nil
		M = {x = 1}
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + M.x
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GksShapeGrowth4ThenStable(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		M = {x = 1}
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + M.x
			end
			return s
		end
		run()
		M.a = 2; run()
		M.b = 3; run()
		M.c = 4; run()
		M.d = 5; run()
		run()
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksModuleReplace8ThenStable(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		local mods = {
			{x = 1, a = 1},
			{x = 2, b = 2},
			{x = 3, c = 3},
			{x = 4, d = 4},
			{x = 5, e = 5},
			{x = 6, f = 6},
			{x = 7, g = 7},
			{x = 8, h = 8},
		}
		M = {x = 0}
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + M.x
			end
			return s
		end
		run()
		for k = 1, #mods do
			M = mods[k]
			run()
		end
		run()
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksDeletedStayNil(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		M = {x = 1}
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + (M.x or 0)
			end
			return s
		end
		run()
		M.x = nil
		run()
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksShapeOrdinaryDictAlt(b *testing.B) {
	runBenchLua(b, `
		local a = {x = 1}
		local b = {x = 3, [false] = 2}
		M = a
		function run()
			local s = 0
			for i = 1, 10000 do
				M = a
				s = s + M.x
				a, b = b, a
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GksWatchedAllOrdinaryDictAlt(b *testing.B) {
	runBenchLua(b, `
		local a = ModA
		local b = {val = 3, [false] = 2}
		M = a
		function run()
			local s = 0
			for i = 1, 10000 do
				M = a
				s = s + M.val
				a, b = b, a
			end
			return s
		end
	`, func(L *LState) {
		noop := func(L *LState) int { return 0 }
		ma := L.RegisterModule("ModA", map[string]LGFunction{"noop": noop}).(*LTable)
		ma.RawSetString("val", LNumber(1))
	})
}

func BenchmarkVM_GksLargeSlotNonStringChurn(b *testing.B) {
	L := NewState()
	defer L.Close()
	noop := func(L *LState) int { return 0 }
	mod := L.RegisterModule("BigMod", map[string]LGFunction{"noop": noop}).(*LTable)
	var targetKey string
	for i := 0; i < 20000; i++ {
		mod.RawSetString(fmt.Sprintf("k_%d", i), LNumber(i+1))
	}
	for i := len(mod.nodes) - 1; i > 16383; i-- {
		if mod.nodes[i].state == nodeLive && mod.nodes[i].key.isString() {
			targetKey = mod.nodes[i].key.str()
			break
		}
	}
	if targetKey == "" {
		b.Fatal("failed to find live key at slot > 16383")
	}
	if err := L.DoString(fmt.Sprintf(`
		function run()
			local s = 0
			for i = 1, 5000 do
				if i %% 8 == 0 then
					BigMod[true] = i
					BigMod[true] = nil
				end
				s = s + BigMod.%s
			end
			return s
		end
		run()
	`, targetKey)); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksBatchShape192(b *testing.B) {
	runBenchLua(b, `
		local a = {x = 1, y = 0}
		local b = {y = 0, x = 2}
		M = a
		function run()
			local s = 0
			for j = 1, 52 do
				M = a
				for i = 1, 192 do
					s = s + M.x
				end
				a, b = b, a
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GksSkewedShapeDict1to31(b *testing.B) {
	runBenchLua(b, `
		local sObj = {x = 1}
		local dObj = {x = 2, [false] = 1}
		M = dObj
		function run()
			local s = 0
			for i = 1, 10000 do
				if i % 32 == 0 then
					M = sObj
				else
					M = dObj
				end
				s = s + M.x
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GksStandaloneShapeEnv(b *testing.B) {
	runBenchLua(b, `
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + MyMod.x
			end
			return s
		end
		setfenv(run, {MyMod = {x = 1}})
	`, nil)
}

func BenchmarkVM_GksNilThenRestore(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		M = {x = 1}
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + (M.x or 0)
			end
			return s
		end
		run()
		M.x = nil
		run()
		M.x = 1
		run()
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksMissingThenPresent(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		M = {}
		function readM()
			return M.x
		end
		local _ = readM()
		M.x = 42
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + readM()
			end
			return s
		end
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksModuleRehashThenStable(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		function run()
			local s = 0
			for i = 1, 5000 do
				s = s + math.abs(-i)
			end
			return s
		end
		run()
		for i = 1, 512 do
			math["ext_" .. i] = i
		end
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksShapeGrowthThenStable(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		M = {x = 1}
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + M.x
			end
			return s
		end
		run()
		M.y = 2
		M.z = 3
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksModuleReplaceThenStable(b *testing.B) {
	L := NewState()
	defer L.Close()
	if err := L.DoString(`
		M = {x = 1}
		function run()
			local s = 0
			for i = 1, 10000 do
				s = s + M.x
			end
			return s
		end
		run()
		M = {x = 2, version = 2}
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_MixedDictShapeEnv(b *testing.B) {
	runBenchLua(b, `
		local function factory()
			return function()
				return math.pi
			end
		end
		local a = factory()
		local b = factory()
		setfenv(b, setmetatable({marker = 1}, {__index = _G}))
		function run()
			local s = 0
			for i = 1, 5000 do
				s = s + a() + b()
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GksUnwatchedAfterDisableChurn(b *testing.B) {
	runBenchLua(b, `
		Temp = {}
		Temp = nil
		M = {x = 1}
		function run()
			local s = 0
			for i = 1, 5000 do
				Z = i
				Z = nil
				s = s + M.x + M.x
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GksOverwriteBoolToTableChurn(b *testing.B) {
	runBenchLua(b, `
		M = false
		M = {x = 1}
		function run()
			local s = 0
			for i = 1, 5000 do
				Z = i
				Z = nil
				s = s + M.x + M.x
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GksZeroIDEnv(b *testing.B) {
	L := NewState()
	defer L.Close()
	zeroEnv := &LTable{}
	mod := L.NewTable()
	mod.RawSetString("x", LNumber(1))
	zeroEnv.RawSetString("M", mod)
	if err := L.DoString(`
		function run()
			local s = 0
			for i = 1, 5000 do
				s = s + M.x + M.x
			end
			return s
		end
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	fn.Env = zeroEnv
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_LocalShapeDictAlt(b *testing.B) {
	runBenchLua(b, `
		local a = {x = 1}
		local b = {x = 2, [false] = 1}
		function run()
			local s = 0
			for i = 1, 5000 do
				local t = (i % 2 == 0) and a or b
				s = s + t.x
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GksBatchWatchedAllDict192(b *testing.B) {
	L := NewState()
	defer L.Close()
	noop := func(ls *LState) int { return 0 }
	modA := L.RegisterModule("BenchDictA", map[string]LGFunction{"noop": noop}).(*LTable)
	modA.RawSetString("x", LNumber(1))
	modB := L.RegisterModule("BenchDictB", map[string]LGFunction{"noop": noop}).(*LTable)
	modB.RawSetString("x", LNumber(2))
	if err := L.DoString(`
		M = BenchDictA
		function run()
			local s = 0
			for r = 1, 20 do
				M = (r % 2 == 0) and BenchDictA or BenchDictB
				for i = 1, 192 do
					s = s + M.x
				end
			end
			return s
		end
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksBatchWatchedAllDict175(b *testing.B) {
	L := NewState()
	defer L.Close()
	noop := func(ls *LState) int { return 0 }
	modA := L.RegisterModule("BenchDict175A", map[string]LGFunction{"noop": noop}).(*LTable)
	modA.RawSetString("x", LNumber(1))
	modB := L.RegisterModule("BenchDict175B", map[string]LGFunction{"noop": noop}).(*LTable)
	modB.RawSetString("x", LNumber(2))
	if err := L.DoString(`
		M = BenchDict175A
		function run()
			local s = 0
			for r = 1, 20 do
				M = (r % 2 == 0) and BenchDict175A or BenchDict175B
				for i = 1, 175 do
					s = s + M.x
				end
			end
			return s
		end
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksBatchDictShape175(b *testing.B) {
	L := NewState()
	defer L.Close()
	noop := func(ls *LState) int { return 0 }
	modA := L.RegisterModule("BenchDictShapeA", map[string]LGFunction{"noop": noop}).(*LTable)
	modA.RawSetString("x", LNumber(1))
	if err := L.DoString(`
		ShapeB = {x = 2, y = 3}
		M = BenchDictShapeA
		function run()
			local s = 0
			for r = 1, 20 do
				M = (r % 2 == 0) and BenchDictShapeA or ShapeB
				for i = 1, 175 do
					s = s + M.x
				end
			end
			return s
		end
	`); err != nil {
		b.Fatal(err)
	}
	fn := L.GetGlobal("run").(*LFunction)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		L.Push(fn)
		L.Call(0, 1)
		L.Pop(1)
	}
}

func BenchmarkVM_GksBatchShapeOwnNil175(b *testing.B) {
	runBenchLua(b, `
		ShapePos = {x = 1, a = 1}
		ShapeNil = {b = 1, x = 2}
		ShapeNil.x = nil
		M = ShapePos
		function run()
			local s = 0
			for r = 1, 20 do
				M = (r % 2 == 0) and ShapePos or ShapeNil
				for i = 1, 175 do
					s = s + (M.x or 0)
				end
			end
			return s
		end
	`, nil)
}

func BenchmarkVM_GksICConflictBatch16(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`
		local a, b = math, table
		a.x = 1
		b.x = 2
		M = a
		function run()
			local z = false
			local s = 0
			for batch = 1, 30 do
				local temp = type
				if z then
	`)
	for i := 0; i < 243; i++ {
		sb.WriteString("s = s + 1\n")
	}
	sb.WriteString(`
				end
				for i = 1, 8 do
					M = a
					for j = 1, 16 do
						s = s + M.x
					end
					a, b = b, a
				end
			end
			return s
		end
	`)
	runBenchLua(b, sb.String(), nil)
}
