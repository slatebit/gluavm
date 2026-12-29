package lua

import (
	"context"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

type spoofNumberExternal struct {
	id int
}

func (s *spoofNumberExternal) String() string   { return "spoof-num" }
func (s *spoofNumberExternal) Type() LValueType { return LTNumber }

type spoofBoolExternal struct {
	id int
}

func (s *spoofBoolExternal) String() string   { return "spoof-bool" }
func (s *spoofBoolExternal) Type() LValueType { return LTBool }

type panicOnTypeExternal struct {
	called *int32
}

func (p *panicOnTypeExternal) String() string { return "panic-ext" }
func (p *panicOnTypeExternal) Type() LValueType {
	if p.called != nil {
		atomic.AddInt32(p.called, 1)
	}
	panic("unexpected Type() invocation on external value")
}

func TestTypedArrayLifecycleAndNaN(t *testing.T) {
	L := NewState()
	defer L.Close()

	// Empty -> Num -> Any monotonic lifecycle; nil and NaN keep Num storage.
	tbNum := L.CreateTable(0, 0)
	if tbNum.arrayKind != arrKindEmpty || tbNum.arrData != nil || tbNum.arrLen != 0 {
		t.Fatalf("expected empty table, got kind=%d data=%v len=%d", tbNum.arrayKind, tbNum.arrData, tbNum.arrLen)
	}
	tbNum.RawSetInt(1, LNil)
	if tbNum.arrayKind != arrKindEmpty || tbNum.arrData != nil {
		t.Fatalf("writing nil to empty table must stay empty")
	}
	tbNum.RawSetInt(1, LNumber(1.5))
	if tbNum.arrayKind != arrKindNum {
		t.Fatalf("expected arrKindNum, got %d", tbNum.arrayKind)
	}
	// Real NaN and adversarial NaN payload >= tagNil must stay Num and not turn into nil holes.
	for idx, bits := range []uint64{
		math.Float64bits(math.NaN()),
		0xfff9_0000_0000_0000,
		0xfff9_0000_0000_0001,
		0xfff9_0000_0000_0002,
		0xffff_ffff_ffff_ffff,
	} {
		pos := idx + 2
		tbNum.RawSetInt(pos, LNumber(math.Float64frombits(bits)))
		if tbNum.arrayKind != arrKindNum {
			t.Fatalf("NaN payload 0x%x unexpectedly upgraded Num array to %d", bits, tbNum.arrayKind)
		}
		got := tbNum.RawGetInt(pos)
		num, ok := got.(LNumber)
		if !ok || !math.IsNaN(float64(num)) {
			t.Fatalf("slot %d (payload 0x%x) = %v (%T), want NaN LNumber", pos, bits, got, got)
		}
	}
	// Writing nil hole must not upgrade Num.
	tbNum.RawSetInt(2, LNil)
	if tbNum.arrayKind != arrKindNum || tbNum.RawGetInt(2) != LNil {
		t.Fatalf("writing nil to Num slot failed: kind=%d got=%v", tbNum.arrayKind, tbNum.RawGetInt(2))
	}
	// Writing string upgrades monotonically to Any.
	tbNum.RawSetInt(2, LString("hello"))
	if tbNum.arrayKind != arrKindAny || tbNum.RawGetInt(2) != LString("hello") {
		t.Fatalf("expected upgrade to arrKindAny, got kind=%d val=%v", tbNum.arrayKind, tbNum.RawGetInt(2))
	}
	// Writing numbers back never downgrades.
	tbNum.RawSetInt(2, LNumber(42))
	if tbNum.arrayKind != arrKindAny {
		t.Fatalf("Any array must not downgrade, got %d", tbNum.arrayKind)
	}

	// Empty -> Bool -> Any monotonic lifecycle; nil stays Bool.
	tbBool := L.CreateTable(0, 0)
	tbBool.RawSetInt(2, LTrue)
	if tbBool.arrayKind != arrKindBool || tbBool.RawGetInt(1) != LNil || tbBool.RawGetInt(2) != LTrue {
		t.Fatalf("expected Bool array with hole at 1, got kind=%d [1]=%v [2]=%v",
			tbBool.arrayKind, tbBool.RawGetInt(1), tbBool.RawGetInt(2))
	}
	tbBool.RawSetInt(3, LFalse)
	tbBool.RawSetInt(2, LNil)
	if tbBool.arrayKind != arrKindBool || tbBool.RawGetInt(2) != LNil || tbBool.RawGetInt(3) != LFalse {
		t.Fatalf("nil/false write on Bool array failed: kind=%d", tbBool.arrayKind)
	}
	tbBool.RawSetInt(1, LNumber(7))
	if tbBool.arrayKind != arrKindAny || tbBool.RawGetInt(1) != LNumber(7) || tbBool.RawGetInt(3) != LFalse {
		t.Fatalf("Bool->Any upgrade failed: kind=%d [1]=%v [3]=%v",
			tbBool.arrayKind, tbBool.RawGetInt(1), tbBool.RawGetInt(3))
	}

	// Jump write in Num array must fill skipped slots with nil holes, never phantom 0.0.
	tbJump := L.CreateTable(0, 0)
	tbJump.RawSetInt(5, LNumber(3.25))
	if tbJump.arrayKind != arrKindNum {
		t.Fatalf("expected arrKindNum, got %d", tbJump.arrayKind)
	}
	for i := 1; i <= 4; i++ {
		if got := tbJump.RawGetInt(i); got != LNil {
			t.Fatalf("jump-written Num slot %d = %v, want nil (no phantom 0.0)", i, got)
		}
	}
	if tbJump.RawGetInt(5) != LNumber(3.25) {
		t.Fatalf("slot 5 = %v, want 3.25", tbJump.RawGetInt(5))
	}

	// External hand-built Proto numConstants NaN payload normalization.
	advNaN := LNumber(math.Float64frombits(0xfff9_0000_0000_0000))
	fp := &FunctionProto{
		NumUsedRegisters: 2,
		Constants:        []LValue{advNaN},
		Code: []uint32{
			opCreateABx(OP_LOADK, 0, 0),
			opCreateABC(OP_ADDVN, 1, 0, 0),
			opCreateABC(OP_RETURN, 1, 2, 0),
		},
	}
	fn := L.NewFunctionFromProto(fp)
	if len(fp.numConstants) != 1 || len(fp.kvals) != 1 {
		t.Fatalf("expected 1 constant in numConstants/kvals, got %d/%d", len(fp.numConstants), len(fp.kvals))
	}
	if fp.kvals[0].bits != canonicalNaNBits || math.Float64bits(float64(fp.numConstants[0])) != canonicalNaNBits {
		t.Fatalf("expected canonical NaN bits 0x%x in kvals/numConstants, got 0x%x / 0x%x",
			canonicalNaNBits, fp.kvals[0].bits, math.Float64bits(float64(fp.numConstants[0])))
	}
	L.Push(fn)
	if err := L.PCall(0, 1, nil); err != nil {
		t.Fatalf("external proto NaN test failed: %v", err)
	}
	ret := L.Get(-1)
	L.Pop(1)
	if n, ok := ret.(LNumber); !ok || !math.IsNaN(float64(n)) {
		t.Fatalf("expected NaN return from external proto ADDVN, got %v (%T)", ret, ret)
	}
}

func TestTypedArraySignedZeroRoundTrip(t *testing.T) {
	L := NewState()
	defer L.Close()

	negZero := LNumber(math.Copysign(0, -1))
	negBits := math.Float64bits(float64(negZero))
	posBits := math.Float64bits(0)

	tb := L.CreateTable(0, 0)
	tb.RawSetInt(1, negZero)
	tb.RawSetInt(2, LNumber(0))
	tb.RawSetInt(3, negZero)
	if tb.arrayKind != arrKindNum {
		t.Fatalf("expected arrKindNum, got %d", tb.arrayKind)
	}
	checkSlot := func(phase string, idx int, wantBits uint64) {
		t.Helper()
		v := tb.RawGetInt(idx)
		n, ok := v.(LNumber)
		if !ok || math.Float64bits(float64(n)) != wantBits {
			t.Fatalf("%s slot %d bits=0x%x, want 0x%x", phase, idx, math.Float64bits(float64(n)), wantBits)
		}
	}
	checkSlot("num", 1, negBits)
	checkSlot("num", 2, posBits)
	checkSlot("num", 3, negBits)

	// Shift via Insert & Remove while Num.
	tb.Insert(2, LNumber(9))
	checkSlot("after-insert-num", 1, negBits)
	checkSlot("after-insert-num", 3, posBits)
	checkSlot("after-insert-num", 4, negBits)
	tb.Remove(2)
	checkSlot("after-remove-num", 1, negBits)
	checkSlot("after-remove-num", 2, posBits)
	checkSlot("after-remove-num", 3, negBits)

	// Upgrade Num -> Any and confirm -0.0 sign bit survives.
	tb.RawSetInt(4, LString("upgrade"))
	if tb.arrayKind != arrKindAny {
		t.Fatalf("expected arrKindAny, got %d", tb.arrayKind)
	}
	checkSlot("after-upgrade", 1, negBits)
	checkSlot("after-upgrade", 2, posBits)
	checkSlot("after-upgrade", 3, negBits)

	// Verify via Lua VM OP_GETTABLE / ipairs / pairs / unpack.
	L.SetGlobal("zt", tb)
	if err := L.DoString(`
		local function isNegZero(x) return x == 0 and 1 / x < 0 end
		assert(isNegZero(zt[1]))
		assert(not isNegZero(zt[2]))
		assert(isNegZero(zt[3]))
		local a, b, c = unpack(zt, 1, 3)
		assert(isNegZero(a) and not isNegZero(b) and isNegZero(c))
		local seen = {}
		for i, v in ipairs(zt) do seen[i] = v end
		assert(isNegZero(seen[1]) and not isNegZero(seen[2]) and isNegZero(seen[3]))
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTypedArrayVMMinIntKey(t *testing.T) {
	L := NewState()
	defer L.Close()

	fn, err := L.LoadString(`
		local t, k = ...
		t[k] = "min_val"
		local r1 = t[k]
		local len1 = #t
		local cnt = 0
		local nk, nv
		for kk, vv in pairs(t) do
			cnt = cnt + 1
			nk, nv = kk, vv
		end
		t[k] = nil
		local r2 = t[k]
		return r1, len1, cnt, nk, nv, r2
	`)
	if err != nil {
		t.Fatal(err)
	}
	if !protoHasOpcode(fn.Proto, OP_SETTABLE) {
		t.Fatalf("expected OP_SETTABLE in compiled proto")
	}

	tb := L.CreateTable(0, 0)
	minIntKey := LNumber(math.MinInt)
	L.Push(fn)
	L.Push(tb)
	L.Push(minIntKey)
	if err := L.PCall(2, 6, nil); err != nil {
		t.Fatalf("MinInt key VM call failed: %v", err)
	}
	r1 := L.Get(-6)
	len1 := L.Get(-5)
	cnt := L.Get(-4)
	nk := L.Get(-3)
	nv := L.Get(-2)
	r2 := L.Get(-1)
	L.Pop(6)

	if r1 != LString("min_val") || len1 != LNumber(0) || cnt != LNumber(1) || nk != minIntKey || nv != LString("min_val") || r2 != LNil {
		t.Fatalf("unexpected MinInt results: r1=%v len1=%v cnt=%v nk=%v nv=%v r2=%v", r1, len1, cnt, nk, nv, r2)
	}
	if tb.arrLen != 0 || tb.hashCount != 0 || tb.intHashCount != 0 {
		t.Fatalf("table not clean after MinInt delete: arrLen=%d hash=%d intHash=%d", tb.arrLen, tb.hashCount, tb.intHashCount)
	}
}

func TestTypedArrayDynamicMaxIndexUpgrade(t *testing.T) {
	origMax := MaxArrayIndex
	defer func() { MaxArrayIndex = origMax }()

	for _, tc := range []struct {
		name string
		init string
		want uint8
	}{
		{"num_to_any", "t = {1, 2, 3, 4}; k = 4", arrKindNum},
		{"bool_to_any", "t = {true, false, true, false}; k = 4", arrKindBool},
	} {
		MaxArrayIndex = origMax
		L := NewState()
		if err := L.DoString(tc.init); err != nil {
			L.Close()
			t.Fatalf("%s init: %v", tc.name, err)
		}
		tb := L.GetGlobal("t").(*LTable)
		if tb.arrayKind != tc.want {
			L.Close()
			t.Fatalf("%s: expected kind %d, got %d", tc.name, tc.want, tb.arrayKind)
		}

		MaxArrayIndex = 3
		if err := L.DoString(`
			t[k] = "upgraded"
			assert(t[4] == "upgraded" and t[k] == "upgraded" and rawget(t, 4) == "upgraded")
			local seen = {}
			local cnt = 0
			local nk
			for step = 1, 10 do
				nk = next(t, nk)
				if nk == nil then break end
				assert(seen[nk] == nil, "duplicate or looped key " .. tostring(nk))
				seen[nk] = t[nk]
				cnt = cnt + 1
			end
			assert(cnt == 4 and seen[4] == "upgraded")
		`); err != nil {
			L.Close()
			t.Fatalf("%s dynamic overwrite failed: %v", tc.name, err)
		}
		if tb.intHashCount != 0 {
			L.Close()
			t.Fatalf("%s: expected intHashCount==0 (no duplicate hash entry), got %d", tc.name, tb.intHashCount)
		}
		seen4 := 0
		tb.ForEach(func(k, v LValue) {
			if k == LNumber(4) {
				seen4++
				if v != LString("upgraded") {
					t.Fatalf("%s: ForEach key 4 = %v, want upgraded", tc.name, v)
				}
			}
		})
		if seen4 != 1 {
			L.Close()
			t.Fatalf("%s: ForEach visited key 4 %d times, want 1", tc.name, seen4)
		}
		L.Close()
	}
}

func TestTypedArrayInsertNilWithoutUpgradeAndWithGrowth(t *testing.T) {
	L := NewState()
	defer L.Close()

	// Exact-capacity literal arrays force growth on insert(t, 2, nil).
	for _, tc := range []struct {
		name     string
		init     string
		wantKind uint8
	}{
		{"num_grow", "t = {10, 20, 30}", arrKindNum},
		{"bool_grow", "t = {true, false, true}", arrKindBool},
		{"any_grow", `t = {"a", "b", "c"}`, arrKindAny},
	} {
		if err := L.DoString(tc.init); err != nil {
			t.Fatal(err)
		}
		tb := L.GetGlobal("t").(*LTable)
		if tb.arrayKind != tc.wantKind {
			t.Fatalf("%s: initial kind=%d, want %d", tc.name, tb.arrayKind, tc.wantKind)
		}
		// Full capacity insert of nil triggers growth without upgrading Num/Bool to Any.
		if err := L.DoString(`table.insert(t, 2, nil)`); err != nil {
			t.Fatal(err)
		}
		if tb.arrayKind != tc.wantKind {
			t.Fatalf("%s: insert(nil) with growth changed kind to %d, want %d", tc.name, tb.arrayKind, tc.wantKind)
		}
		if tb.RawGetInt(2) != LNil || tb.arrLen != 4 {
			t.Fatalf("%s: unexpected state after growth insert(nil): [2]=%v arrLen=%d", tc.name, tb.RawGetInt(2), tb.arrLen)
		}
		// Second insert(nil) within capacity also preserves storage kind.
		if err := L.DoString(`table.insert(t, 1, nil)`); err != nil {
			t.Fatal(err)
		}
		if tb.arrayKind != tc.wantKind || tb.RawGetInt(1) != LNil || tb.arrLen != 5 {
			t.Fatalf("%s: unexpected state after in-cap insert(nil): kind=%d [1]=%v arrLen=%d",
				tc.name, tb.arrayKind, tb.RawGetInt(1), tb.arrLen)
		}
	}
}

func TestTypedArrayAppendOverTrailingNil(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		t = {1, 2, 3}
		t[3] = nil
		table.insert(t, "x")
		assert(t[1] == 1 and t[2] == 2 and t[3] == "x" and t[4] == nil and #t == 3)
	`); err != nil {
		t.Fatal(err)
	}
	tb := L.GetGlobal("t").(*LTable)
	if tb.arrayKind != arrKindAny || tb.arrLen != 3 {
		t.Fatalf("expected Any len=3 after trailing-nil heterogeneous append, got kind=%d len=%d", tb.arrayKind, tb.arrLen)
	}
}

func TestTypedArraySparseAbsorbCompatibleAndUpgrade(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Compatible absorption: t[40] = 400 in hash, fill 1..39, skip 40, write 41.
	if err := L.DoString(`
		t1 = {}
		t1[40] = 400
		for i = 1, 39 do t1[i] = i end
		t1[41] = 41
		assert(t1[40] == 400 and t1[41] == 41 and #t1 == 41)
		local cnt = 0
		for k, v in pairs(t1) do
			cnt = cnt + 1
			if k == 40 then assert(v == 400) end
		end
		assert(cnt == 41)
	`); err != nil {
		t.Fatal(err)
	}
	t1 := L.GetGlobal("t1").(*LTable)
	if t1.arrayKind != arrKindNum || t1.intHashCount != 0 {
		t.Fatalf("compatible sparse absorb should stay Num with 0 intHashCount, got kind=%d intHash=%d", t1.arrayKind, t1.intHashCount)
	}

	// 2. Heterogeneous absorption: t[40] = "forty" in hash, fill 1..39, skip 40, write 41.
	if err := L.DoString(`
		t2 = {}
		t2[40] = "forty"
		for i = 1, 39 do t2[i] = i end
		t2[41] = 41
		assert(t2[40] == "forty" and t2[41] == 41 and #t2 == 41)
		local cnt = 0
		for k, v in pairs(t2) do
			cnt = cnt + 1
			if k == 40 then assert(v == "forty") end
		end
		assert(cnt == 41)
	`); err != nil {
		t.Fatal(err)
	}
	t2 := L.GetGlobal("t2").(*LTable)
	if t2.arrayKind != arrKindAny || t2.intHashCount != 0 {
		t.Fatalf("heterogeneous sparse absorb should upgrade to Any with 0 intHashCount, got kind=%d intHash=%d", t2.arrayKind, t2.intHashCount)
	}
}

func TestTypedArraySetListEdgeCases(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Overwriting explicit integer keys with nil via OP_SETLIST.
	if err := L.DoString(`
		local a = { [1] = 100, nil }
		assert(a[1] == nil)

		local b = { [2] = 200, 100, nil }
		assert(b[1] == 100 and b[2] == nil)

		local function f() return 10, nil end
		local c = { [2] = 20, f() }
		assert(c[1] == 10 and c[2] == nil)
	`); err != nil {
		t.Fatalf("SetList overwrite existing failed: %v", err)
	}

	// 2. Pure-append trailing nil trimming and all-nil zero-allocation literal.
	if err := L.DoString(`
		tAllNil = { nil, nil, nil }
		assert(#tAllNil == 0)
		local x = { nil, 2, nil }
		assert(#x == 2 and x[1] == nil and x[2] == 2 and x[3] == nil)
		local y = { nil, false, nil }
		assert(#y == 2 and y[1] == nil and y[2] == false and y[3] == nil)
	`); err != nil {
		t.Fatalf("SetList trailing nil failed: %v", err)
	}
	tAllNil := L.GetGlobal("tAllNil").(*LTable)
	if tAllNil.arrayKind != arrKindEmpty || tAllNil.arrData != nil {
		t.Fatalf("all-nil literal should remain Empty without backing alloc, got kind=%d data=%v", tAllNil.arrayKind, tAllNil.arrData)
	}

	// 3. Cross-batch gap: 49 numbers, 50th nil, 51st number.
	var sb strings.Builder
	sb.WriteString("tGap = {")
	for i := 1; i <= 49; i++ {
		sb.WriteString("1,")
	}
	sb.WriteString("nil, 51}\nassert(tGap[49] == 1 and tGap[50] == nil and tGap[51] == 51 and #tGap == 51)")
	if err := L.DoString(sb.String()); err != nil {
		t.Fatalf("SetList cross-batch gap failed: %v", err)
	}
	tGap := L.GetGlobal("tGap").(*LTable)
	if tGap.arrayKind != arrKindNum || tGap.arrLen != 51 {
		t.Fatalf("expected cross-batch gap table to stay Num len=51, got kind=%d len=%d", tGap.arrayKind, tGap.arrLen)
	}

	// 4. B==0 sparse multi-return: 63 nils + 42 must go to hash with #t == 0.
	if err := L.DoString(`
		local function sparse64()
			local a = {}
			a[64] = 42
			return unpack(a, 1, 64)
		end
		tSparse = { sparse64() }
		assert(tSparse[64] == 42 and #tSparse == 0)
	`); err != nil {
		t.Fatalf("SetList sparse multi-return failed: %v", err)
	}
	tSparse := L.GetGlobal("tSparse").(*LTable)
	if tSparse.arrLen != 0 || tSparse.intHashCount != 1 {
		t.Fatalf("expected B==0 sparse64 in hash, got arrLen=%d intHashCount=%d", tSparse.arrLen, tSparse.intHashCount)
	}

	// 5. Re-entrant debug.setlocal target replacement: zero-result ok, non-table raises at OP_SETLIST line,
	//    external value does not invoke Type(), and swapped old table maintains removedHigh.
	var extTypeCalls int32
	L.SetGlobal("panicExt", &panicOnTypeExternal{called: &extTypeCalls})
	if err := L.DoString(`
		local function swapZero()
			for idx = 1, 10 do
				local _, v = debug.getlocal(2, idx)
				if type(v) == "table" then
					debug.setlocal(2, idx, 123)
					break
				end
			end
		end
		local z = { swapZero() }
		assert(z == 123)

		local function swapToExt()
			for idx = 1, 10 do
				local _, v = debug.getlocal(2, idx)
				if type(v) == "table" then
					debug.setlocal(2, idx, panicExt)
					break
				end
			end
			return 1
		end
		local ok, errMsg = pcall(function()
			local bad = {
				swapToExt()
			}
			return bad
		end)
		assert(not ok and string.find(tostring(errMsg), "attempt to index", 1, true))

		-- Swap in an older table that was previously shrunk via table.remove (removedHigh > 0).
		local old = { 1, 2, 3, 4 }
		old.tag = "keep"
		table.remove(old)
		table.remove(old)
		local function swapOld()
			for idx = 1, 10 do
				local _, v = debug.getlocal(2, idx)
				if type(v) == "table" and v ~= old then
					debug.setlocal(2, idx, old)
					break
				end
			end
			return 99
		end
		local out = { swapOld(), 100, 101, 102 }
		assert(out == old and old[1] == 99 and old[4] == 102 and old.tag == "keep")
		local seen = 0
		for _ in pairs(old) do seen = seen + 1 end
		assert(seen == 5)
	`); err != nil {
		t.Fatalf("SetList re-entrant target test failed: %v", err)
	}
	if atomic.LoadInt32(&extTypeCalls) != 0 {
		t.Fatalf("OP_SETLIST error path invoked external Type() %d times", extTypeCalls)
	}

	// 6. Verify error line number on extended C==0 OP_SETLIST (>25550? No, C==0 fires for >511*50 or synthetic).
	// Verify normal OP_SETLIST line accuracy explicitly.
	L2 := NewState()
	defer L2.Close()
	fnLine, err := L2.LoadString(
		"local function swap()\n" + // line 1
			"  for i = 1, 8 do\n" + // line 2
			"    local _, v = debug.getlocal(2, i)\n" + // line 3
			"    if type(v) == 'table' then debug.setlocal(2, i, 'not-table'); break end\n" + // line 4
			"  end\n" + // line 5
			"  return 1\n" + // line 6
			"end\n" + // line 7
			"local x = {\n" + // line 8
			"  swap()\n" + // line 9
			"}\n" + // line 10
			"return x\n")
	if err != nil {
		t.Fatal(err)
	}
	L2.Push(fnLine)
	callErr := L2.PCall(0, 1, nil)
	if callErr == nil || !strings.Contains(callErr.Error(), "attempt to index a string value") {
		t.Fatalf("expected string index error on OP_SETLIST, got %v", callErr)
	}
	if !strings.Contains(callErr.Error(), ":10:") && !strings.Contains(callErr.Error(), ":9:") {
		t.Fatalf("expected OP_SETLIST error line 9 or 10, got %v", callErr)
	}
}

func TestTypedArrayRemoveLogicalTailAndGCRelease(t *testing.T) {
	L := NewState()
	defer L.Close()

	// Logical tail remove (Len() < arrLen) across Num, Bool, Any.
	if err := L.DoString(`
		local a = {10, 20, 30}; a[3] = nil
		assert(table.remove(a) == 20 and #a == 1 and a[1] == 10 and a[2] == nil)

		local b = {true, false, true}; b[3] = nil
		assert(table.remove(b) == false and #b == 1 and b[1] == true and b[2] == nil)

		local c = {"x", "y", "z"}; c[3] = nil
		assert(table.remove(c) == "y" and #c == 1 and c[1] == "x" and c[2] == nil)
	`); err != nil {
		t.Fatal(err)
	}

	// Verify Any tail Remove(-1) clears backing pointer so popped object is collected by GC.
	var collected int32
	tb := L.CreateTable(0, 0)
	func() {
		tb.Append(LString("keep"))
		elem := L.NewTable()
		runtime.SetFinalizer(elem, func(*LTable) {
			atomic.StoreInt32(&collected, 1)
		})
		tb.Append(elem)
		popped := tb.Remove(-1)
		if popped != elem {
			t.Fatalf("Remove(-1) mismatch")
		}
	}()
	for i := 0; i < 20 && atomic.LoadInt32(&collected) == 0; i++ {
		runtime.GC()
		runtime.Gosched()
	}
	if atomic.LoadInt32(&collected) == 0 {
		t.Fatalf("popped object from Any array tail was still pinned by backing storage")
	}
	runtime.KeepAlive(tb)
}

func TestTypedArrayIPairsArityAndGetTableIMetaMiss(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		local tables = {
			{10, 20, 30},
			{true, false, true},
			{"a", "b", "c"},
		}
		for _, tbl in ipairs(tables) do
			local c1 = 0
			for i in ipairs(tbl) do c1 = c1 + i end
			assert(c1 == 6)

			local c2 = 0
			for i, v in ipairs(tbl) do
				assert(v == tbl[i])
				c2 = c2 + 1
			end
			assert(c2 == 3)

			for i, v, w, z in ipairs(tbl) do
				assert(v == tbl[i] and w == nil and z == nil)
				w = 999
				z = "dirty"
			end
		end

		-- OP_GETTABLEI out-of-bounds metatable __index fallback across Num, Bool, Any.
		local mt = { __index = function(_, k) return k * 100 end }
		local n = setmetatable({1}, mt)
		local b = setmetatable({true}, mt)
		local a = setmetatable({"x"}, mt)
		assert(n[2] == 200 and b[2] == 200 and a[2] == 200)
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTypedArrayForEachVisibilityAndShrinkHash(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. In-bounds heterogeneous overwrite and delete during ForEach must be visible.
	tb := L.CreateTable(0, 0)
	tb.RawSetInt(1, LNumber(1))
	tb.RawSetInt(2, LNumber(2))
	tb.RawSetInt(3, LNumber(3))
	if tb.arrayKind != arrKindNum {
		t.Fatalf("expected arrKindNum")
	}
	got := map[int]LValue{}
	tb.ForEach(func(k, v LValue) {
		iv := int(k.(LNumber))
		got[iv] = v
		if iv == 1 {
			tb.RawSetInt(2, LString("s"))
			tb.RawSetInt(3, LNil)
		}
	})
	if len(got) != 2 || got[1] != LNumber(1) || got[2] != LString("s") {
		t.Fatalf("unexpected ForEach visibility result: %+v", got)
	}

	// 2. Auto-grown Bool array shrunk to 1, upgraded to Any (trimming cap to 32),
	//    then re-inserting key 40 into hash must NOT cause key 40 to be visited twice.
	tb2 := L.CreateTable(0, 0)
	for i := 1; i <= 1024; i++ {
		tb2.RawSetInt(i, LTrue)
	}
	if tb2.arrayKind != arrKindBool {
		t.Fatalf("expected arrKindBool")
	}
	seen40 := 0
	mutated := false
	tb2.ForEach(func(k, v LValue) {
		if k == LNumber(40) {
			seen40++
			if !mutated {
				mutated = true
				for tb2.Len() > 1 {
					tb2.Remove(-1)
				}
				tb2.RawSetInt(1, LString("x"))
				tb2.RawSetInt(40, LTrue)
			}
		}
	})
	if seen40 != 1 {
		t.Fatalf("ForEach visited re-inserted key 40 %d times, want 1", seen40)
	}
}

func TestTypedArrayRawUpgradeWithMetatable(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		local calls = 0
		local mt = {
			__newindex = function(tbl, k, v)
				calls = calls + 1
				rawset(tbl, k, v)
			end
		}
		local t = setmetatable({1, 2, 3}, mt)
		-- rawset upgrades Num -> Any without triggering __newindex.
		rawset(t, 1, "raw")
		assert(calls == 0 and t[1] == "raw")

		-- Existing non-nil slot heterogeneous overwrite must not trigger __newindex.
		local t2 = setmetatable({true, false}, mt)
		t2[2] = "override"
		assert(calls == 0 and t2[2] == "override")

		-- Missing slot triggers __newindex which recursively calls rawset and upgrades.
		local t3 = setmetatable({1, nil, 3}, mt)
		t3[2] = "via_meta"
		assert(calls == 1 and t3[2] == "via_meta")
	`); err != nil {
		t.Fatal(err)
	}

	// Zero-value &LTable{} with Raw API must work cleanly.
	zt := &LTable{}
	zt.RawSetInt(1, LNumber(11))
	zt.RawSetInt(1, LString("z"))
	if zt.RawGetInt(1) != LString("z") || zt.Len() != 1 {
		t.Fatalf("zero-value LTable Raw API failed: [1]=%v len=%d", zt.RawGetInt(1), zt.Len())
	}
}

func TestTypedArrayExternalValueClassification(t *testing.T) {
	L := NewState()
	defer L.Close()

	var typeCalls int32
	extNum := &spoofNumberExternal{id: 1}
	extBool := &spoofBoolExternal{id: 2}
	extStr := customStringExternalValue{s: "spoof-str"}
	extPanic := &panicOnTypeExternal{called: &typeCalls}

	L.SetGlobal("extNum", extNum)
	L.SetGlobal("extBool", extBool)
	L.SetGlobal("extStr", extStr)
	L.SetGlobal("extPanic", extPanic)

	if err := L.DoString(`
		t1 = { extNum, 2 }
		t2 = { extBool, true }
		t3 = { extPanic, 1 }
		t4 = { extStr, "b" }
	`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"t1", "t2", "t3", "t4"} {
		tb := L.GetGlobal(name).(*LTable)
		if tb.arrayKind != arrKindAny {
			t.Fatalf("%s with external LValue must be arrKindAny, got %d", name, tb.arrayKind)
		}
	}
	if L.GetGlobal("t1").(*LTable).RawGetInt(1) != extNum {
		t.Fatalf("extNum identity lost")
	}
	if L.GetGlobal("t2").(*LTable).RawGetInt(1) != extBool {
		t.Fatalf("extBool identity lost")
	}
	if atomic.LoadInt32(&typeCalls) != 0 {
		t.Fatalf("array classification invoked external Type() %d times", typeCalls)
	}
}

func TestTypedArrayFractionalIndexAndMixedAppend(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		local t = {10, 20, 30}
		t[1.5] = 99
		t[2.5] = 88
		t[0] = 77
		t[-1] = 66
		assert(t[1] == 10 and t[2] == 20 and t[3] == 30)
		assert(t[1.5] == 99 and t[2.5] == 88 and t[0] == 77 and t[-1] == 66)

		-- Append incompatible value while spare capacity exists.
		local b = {}
		b[1] = true
		local idx = 2
		b[idx] = 123
		assert(b[1] == true and b[2] == 123 and #b == 2)
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTypedArrayExplicitReserveAndCapacityArithmetic(t *testing.T) {
	origMax := MaxArrayIndex
	defer func() { MaxArrayIndex = origMax }()

	L := NewState()
	defer L.Close()

	// 1. Explicit CreateTable reserve is preserved on in-reserve upgrade.
	tb1 := L.CreateTable(4096, 0)
	tb1.RawSetInt(1, LNumber(1))
	tb1.RawSetInt(1, LString("upgrade"))
	if tb1.arrayKind != arrKindAny || tb1.arrCap != 4096 {
		t.Fatalf("explicit reserve lost on upgrade: kind=%d cap=%d", tb1.arrayKind, tb1.arrCap)
	}

	// 2. Small explicit reserve CreateTable(1,0) clears explicit flag once auto-grown,
	//    so popping empty and upgrading trims capacity cleanly.
	tb2 := L.CreateTable(1, 0)
	for i := 1; i <= 2048; i++ {
		tb2.RawSetInt(i, LTrue)
	}
	if (tb2.flags & tableFlagExplicitArrayCap) != 0 {
		t.Fatalf("expected tableFlagExplicitArrayCap to clear after auto-growth")
	}
	for tb2.Len() > 0 {
		tb2.Remove(-1)
	}
	tb2.RawSetInt(1, LString("new"))
	if tb2.arrayKind != arrKindAny || tb2.arrCap > 64 {
		t.Fatalf("popped-empty grown Bool should trim cap on upgrade, got kind=%d cap=%d", tb2.arrayKind, tb2.arrCap)
	}

	// 3. Large mixed constructor preserves OP_NEWTABLE capacity on batch-2 upgrade.
	var sb strings.Builder
	sb.WriteString("tLargeMix = {")
	for i := 1; i <= 50; i++ {
		sb.WriteString("1,")
	}
	sb.WriteString(`"mix",`)
	for i := 52; i <= 1200; i++ {
		sb.WriteString("2,")
	}
	sb.WriteString("}")
	if err := L.DoString(sb.String()); err != nil {
		t.Fatal(err)
	}
	tMix := L.GetGlobal("tLargeMix").(*LTable)
	wantMixCap := fb2Int(int2Fb(1200))
	if tMix.arrayKind != arrKindAny || tMix.arrLen != 1200 || tMix.arrCap != wantMixCap || tMix.RawGetInt(51) != LString("mix") {
		t.Fatalf("large mixed constructor state mismatch: kind=%d len=%d cap=%d (want %d) [51]=%v",
			tMix.arrayKind, tMix.arrLen, tMix.arrCap, wantMixCap, tMix.RawGetInt(51))
	}

	// 4. MaxArrayIndex edge values including <= 1 must never relax cap to math.MaxInt.
	for _, maxVal := range []int{math.MinInt, -1, 0, 1, 2, 3, math.MaxInt} {
		MaxArrayIndex = origMax
		tb := L.CreateTable(8192, 0)
		tb.RawSetInt(1, LTrue)
		MaxArrayIndex = maxVal
		tb.RawSetInt(1, LString("x"))
		if tb.arrayKind != arrKindAny || tb.RawGetInt(1) != LString("x") {
			t.Fatalf("MaxArrayIndex=%d upgrade failed: kind=%d val=%v", maxVal, tb.arrayKind, tb.RawGetInt(1))
		}
		if maxVal <= 1 && tb.arrCap != 1 {
			t.Fatalf("MaxArrayIndex=%d: expected cap clamped to needLen=1, got %d", maxVal, tb.arrCap)
		}
		if maxVal == 2 && tb.arrCap != 1 {
			t.Fatalf("MaxArrayIndex=2: expected cap=1, got %d", tb.arrCap)
		}
		if maxVal == 3 && tb.arrCap != 2 {
			t.Fatalf("MaxArrayIndex=3: expected cap=2, got %d", tb.arrCap)
		}
	}
}

func TestTypedArrayDeferredHintEmptyReads(t *testing.T) {
	L := NewState()
	defer L.Close()

	tb := L.CreateTable(1000, 0)
	if tb.arrData != nil || tb.arrCap != 1000 || tb.arrayKind != arrKindEmpty {
		t.Fatalf("expected deferred empty hint, got data=%v cap=%d kind=%d", tb.arrData, tb.arrCap, tb.arrayKind)
	}
	if tb.RawGetInt(1) != LNil || tb.RawGetInt(500) != LNil || tb.RawGet(LNumber(1)) != LNil {
		t.Fatalf("expected nil reads on deferred empty table")
	}
	if tb.Len() != 0 || tb.MaxN() != 0 {
		t.Fatalf("expected Len=0 MaxN=0, got %d %d", tb.Len(), tb.MaxN())
	}
	if k, v := tb.Next(LNil); k != LNil || v != LNil {
		t.Fatalf("expected empty Next, got (%v, %v)", k, v)
	}
	tb.ForEach(func(k, v LValue) {
		t.Fatalf("unexpected ForEach entry (%v, %v)", k, v)
	})
	L.SetGlobal("dt", tb)
	if err := L.DoString(`
		assert(dt[1] == nil and dt[999] == nil and #dt == 0)
		for _ in ipairs(dt) do error("unexpected ipairs") end
		for _ in pairs(dt) do error("unexpected pairs") end
		assert(unpack(dt) == nil)
		assert(table.concat(dt) == "")
		table.sort(dt)
		assert(table.remove(dt) == nil)
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTypedArrayContextPCOnUpgradeAndAppend(t *testing.T) {
	// 1. In-bounds upgrade must NOT prematurely sync cf.Pc.
	{
		L := NewState()
		defer L.Close()
		fn, err := L.LoadString("local t = {1}\nlocal k = 1\nt[k] = 's'\nfor i = 1, 128 do end\nreturn t[1]")
		if err != nil {
			t.Fatal(err)
		}
		var observedLine int
		var observedCalls int32
		ctx, cancel := context.WithCancel(context.Background())
		cctx := &countingCancelContext{
			Context: ctx,
			cancel:  cancel,
			onErrCheck: func(call int32) {
				if call == 2 {
					if dbg, ok := L.GetStack(0); ok {
						_, _ = L.GetInfo("l", dbg, LNil)
						observedLine = dbg.CurrentLine
						observedCalls++
					}
				}
			},
		}
		L.SetContext(cctx)
		L.Push(fn)
		if err := L.PCall(0, 1, nil); err != nil {
			t.Fatal(err)
		}
		if L.Get(-1) != LString("s") || observedCalls != 1 || observedLine != -1 {
			t.Fatalf("in-bounds upgrade PC mismatch: val=%v calls=%d line=%d (want -1)", L.Get(-1), observedCalls, observedLine)
		}
	}

	// 2. Out-of-bounds append syncs cf.Pc to the append line (preserving existing observability).
	{
		L := NewState()
		defer L.Close()
		fn, err := L.LoadString("local t = {}\nlocal k = 1\nt[k] = 42\nfor i = 1, 128 do end\nreturn t[1]")
		if err != nil {
			t.Fatal(err)
		}
		var observedLine int
		var observedCalls int32
		ctx, cancel := context.WithCancel(context.Background())
		cctx := &countingCancelContext{
			Context: ctx,
			cancel:  cancel,
			onErrCheck: func(call int32) {
				if call == 2 {
					if dbg, ok := L.GetStack(0); ok {
						_, _ = L.GetInfo("l", dbg, LNil)
						observedLine = dbg.CurrentLine
						observedCalls++
					}
				}
			},
		}
		L.SetContext(cctx)
		L.Push(fn)
		if err := L.PCall(0, 1, nil); err != nil {
			t.Fatal(err)
		}
		if L.Get(-1) != LNumber(42) || observedCalls != 1 || observedLine != 3 {
			t.Fatalf("out-of-bounds append PC mismatch: val=%v calls=%d line=%d (want 3)", L.Get(-1), observedCalls, observedLine)
		}
	}
}

func TestTypedArrayInvalidImmediateProtoValidation(t *testing.T) {
	L := NewState()
	defer L.Close()

	badProtos := []struct {
		name      string
		fpf       int
		fp        *FunctionProto
	}{
		{
			name: "gettablei_zero",
			fp: &FunctionProto{
				NumUsedRegisters: 2,
				Code:             []uint32{opCreateABC(OP_GETTABLEI, 0, 1, 0), opCreateABC(OP_RETURN, 0, 1, 0)},
			},
		},
		{
			name: "settablei_zero",
			fp: &FunctionProto{
				NumUsedRegisters: 2,
				Code:             []uint32{opCreateABC(OP_SETTABLEI, 0, 0, 1), opCreateABC(OP_RETURN, 0, 1, 0)},
			},
		},
		{
			name: "setlist_ext_zero",
			fp: &FunctionProto{
				NumUsedRegisters: 3,
				Code:             []uint32{opCreateABC(OP_SETLIST, 0, 1, 0), 0, opCreateABC(OP_RETURN, 0, 1, 0)},
			},
		},
		{
			name: "setlist_ext_overflow",
			fpf:  math.MaxInt / 2,
			fp: &FunctionProto{
				NumUsedRegisters: 3,
				Code:             []uint32{opCreateABC(OP_SETLIST, 0, 1, 0), 4, opCreateABC(OP_RETURN, 0, 1, 0)},
			},
		},
		{
			name: "setlist_add_overflow",
			fpf:  math.MaxInt - 5,
			fp: &FunctionProto{
				NumUsedRegisters: 12,
				Code: []uint32{
					opCreateABC(OP_SETLIST, 0, 6, 2),
					opCreateABC(OP_RETURN, 0, 1, 0),
				},
			},
		},
	}

	origFPF := FieldsPerFlush
	defer func() { FieldsPerFlush = origFPF }()
	for _, tc := range badProtos {
		if tc.fpf != 0 {
			FieldsPerFlush = tc.fpf
		} else {
			FieldsPerFlush = origFPF
		}
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("%s: expected panic on invalid external proto", tc.name)
				}
			}()
			_ = L.NewFunctionFromProto(tc.fp)
		}()
	}
	FieldsPerFlush = origFPF

	// Verify exact error line number on extended C==0 OP_SETLIST when target is not a table.
	// Extended word intentionally uses a distinct line number (99) so pointing PC at it would fail.
	fpExt := &FunctionProto{
		SourceName:         "ext_setlist.lua",
		NumUsedRegisters:   3,
		Constants:          []LValue{LString("not-table"), LNumber(7)},
		DbgSourcePositions: []int{10, 11, 42, 99, 43},
		Code: []uint32{
			opCreateABx(OP_LOADK, 0, 0),
			opCreateABx(OP_LOADK, 1, 1),
			opCreateABC(OP_SETLIST, 0, 1, 0),
			2, // extended batch C=2
			opCreateABC(OP_RETURN, 0, 1, 0),
		},
	}
	fnExt := L.NewFunctionFromProto(fpExt)
	L.Push(fnExt)
	errExt := L.PCall(0, 0, nil)
	if errExt == nil || !strings.Contains(errExt.Error(), "ext_setlist.lua:42:") {
		t.Fatalf("expected extended OP_SETLIST error at line 42, got %v", errExt)
	}
}

func TestTypedArraySortReentrancyAndOrder(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		-- 1. Negative numbers, floats, duplicates on Num array.
		local nums = { -0.5, 10, -100, 0, 3.25, -1, 10, -100 }
		table.sort(nums)
		local want = { -100, -100, -1, -0.5, 0, 3.25, 10, 10 }
		for i = 1, #want do assert(nums[i] == want[i], "num sort mismatch at " .. i) end

		-- 2. Dense string array sort.
		local strs = { "pear", "apple", "orange", "banana", "apple" }
		table.sort(strs)
		assert(table.concat(strs, ",") == "apple,apple,banana,orange,pear")

		-- 2b. Any-kind table refilled with pure finite numbers must sort accurately.
		anyNum = { "temporary" }
		for i = 1, 64 do anyNum[i] = ((i * 37) % 64) - 32 end
		table.sort(anyNum)
		for i = 1, 64 do
			assert(anyNum[i] == i - 33, "anyNum sort mismatch at " .. i)
		end

		-- 2c. Any-kind table with mixed types falls back to comparison error.
		local mixedSort = { 3, "a", 1 }
		assert(not pcall(table.sort, mixedSort))

		-- 3. Default sort with internal hole must raise compare-with-nil error.
		local hole = { 3, nil, 1, 2 }
		local ok = pcall(table.sort, hole)
		assert(not ok, "expected compare error on holey array")

		-- 4. Custom comparator upgrading Num -> Any mid-sort must mutate live table, not stale slice.
		local live = { 5, 3, 4, 1, 2 }
		local upgraded = false
		table.sort(live, function(a, b)
			if not upgraded then
				upgraded = true
				live[6] = "sentinel"
			end
			return a < b
		end)
		-- 5. Custom comparator on Num, Bool, and object (Any) arrays plus mid-sort shrink.
		local cnum = { 9, 2, 7, 4, 1, 8, 3, 6, 5 }
		table.sort(cnum, function(a, b) return a > b end)
		for i = 1, 9 do assert(cnum[i] == 10 - i) end

		local cbool = { true, false, true, false, false, true }
		table.sort(cbool, function(a, b) return (not a) and b end)
		assert(cbool[1] == false and cbool[2] == false and cbool[3] == false and cbool[4] == true and cbool[6] == true)

		local cobjs = { { x = 3 }, { x = 1 }, { x = 4 }, { x = 2 } }
		table.sort(cobjs, function(a, b) return a.x < b.x end)
		for i = 1, 4 do assert(cobjs[i].x == i) end

		local shrink = { 5, 1, 4, 2, 3 }
		local shrunk = false
		table.sort(shrink, function(a, b)
			if not shrunk then
				shrunk = true
				table.remove(shrink)
			end
			if a == nil then return false end
			if b == nil then return true end
			return a < b
		end)
		assert(shrink[1] == 1 and shrink[2] == 2)

		assert(live[1] == 1 and live[2] == 2 and live[3] == 3 and live[4] == 4 and live[5] == 5 and live[6] == "sentinel")
	`); err != nil {
		t.Fatal(err)
	}
	if anyNum := L.GetGlobal("anyNum").(*LTable); anyNum.arrayKind != arrKindAny {
		t.Fatalf("expected refilled anyNum table to stay arrKindAny, got %d", anyNum.arrayKind)
	}
}

func TestTypedArrayShapeCoexistence(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		a = { x = 1, y = 2 }
		a[1] = 10
		a[2] = 20

		b = { 10, 20, 30 }
		b.x = 1
		b.y = 2

		assert(a.x == 1 and a.y == 2 and a[1] == 10 and a[2] == 20 and #a == 2)
		assert(b.x == 1 and b.y == 2 and b[1] == 10 and b[2] == 20 and b[3] == 30 and #b == 3)
	`); err != nil {
		t.Fatal(err)
	}
	ta := L.GetGlobal("a").(*LTable)
	tb := L.GetGlobal("b").(*LTable)
	if ta.record == nil || ta.arrayKind != arrKindNum {
		t.Fatalf("table a must keep Shape + Num array, got record=%v kind=%d", ta.record != nil, ta.arrayKind)
	}
	if tb.record == nil || tb.arrayKind != arrKindNum {
		t.Fatalf("table b must keep Shape + Num array, got record=%v kind=%d", tb.record != nil, tb.arrayKind)
	}
}

func TestTypedArray3DChecksum(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		local dim = 24
		local img = {}
		local x, y, z = 0, 0, 0
		while true do
			x = x + 1
			if x >= dim then
				x = 0
				y = y + 1
				if y >= dim then
					y = 0
					z = z + 1
					if z >= dim then break end
				end
			end
			local pos = (z * dim + y) * dim + x
			img[pos] = x * x + y * 3 + z * 7
		end
		local sum = 0
		local expected = 0
		for zz = 0, dim - 1 do
			for yy = 0, dim - 1 do
				for xx = 0, dim - 1 do
					local pos = (zz * dim + yy) * dim + xx
					if pos >= 1 then
						local want = xx * xx + yy * 3 + zz * 7
						assert(img[pos] == want, "mismatch at " .. pos)
						sum = sum + img[pos]
						expected = expected + want
					end
				end
			end
		end
		assert(sum == expected and #img == dim * dim * dim - 1)
		gImg = img
	`); err != nil {
		t.Fatal(err)
	}
	img := L.GetGlobal("gImg").(*LTable)
	if img.arrayKind != arrKindNum {
		t.Fatalf("expected 3D image array to remain arrKindNum, got %d", img.arrayKind)
	}
}

func TestTypedArrayConcurrentReadOnly(t *testing.T) {
	base := NewState()
	if err := base.DoString(`
		numT = {}
		boolT = {}
		anyT = {}
		for i = 1, 200 do
			numT[i] = i * 1.5
			boolT[i] = (i % 2 == 0)
			anyT[i] = "v" .. i
		end
	`); err != nil {
		base.Close()
		t.Fatal(err)
	}
	numT := base.GetGlobal("numT").(*LTable)
	boolT := base.GetGlobal("boolT").(*LTable)
	anyT := base.GetGlobal("anyT").(*LTable)
	base.Close()

	if numT.arrayKind != arrKindNum || boolT.arrayKind != arrKindBool || anyT.arrayKind != arrKindAny {
		t.Fatalf("unexpected kinds: num=%d bool=%d any=%d", numT.arrayKind, boolT.arrayKind, anyT.arrayKind)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			L := NewState()
			defer L.Close()
			L.SetGlobal("numT", numT)
			L.SetGlobal("boolT", boolT)
			L.SetGlobal("anyT", anyT)
			if err := L.DoString(`
				for r = 1, 20 do
					assert(#numT == 200 and #boolT == 200 and #anyT == 200)
					local s = 0
					for i, v in ipairs(numT) do s = s + v end
					assert(s == 30150)
					local bt = 0
					for _, v in pairs(boolT) do if v then bt = bt + 1 end end
					assert(bt == 100)
					local a1, a2, a3 = unpack(numT, 1, 3)
					assert(a1 == 1.5 and a2 == 3.0 and a3 == 4.5)
					assert(anyT[1] == "v1" and anyT[200] == "v200")
				end
			`); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestTypedArrayLTableSize(t *testing.T) {
	want := uintptr(112)
	if unsafe.Sizeof(uintptr(0)) == 4 {
		want = 72
	}
	if got := unsafe.Sizeof(LTable{}); got != want {
		t.Fatalf("sizeof(LTable) = %d, want %d", got, want)
	}
	if got, wantTV := tvalueSize, unsafe.Sizeof(tvalue{}); got != wantTV {
		t.Fatalf("tvalueSize = %d, want %d", got, wantTV)
	}
}

func TestTypedArrayMaxNAfterDynamicLimitChange(t *testing.T) {
	origMax := MaxArrayIndex
	defer func() { MaxArrayIndex = origMax }()

	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		t = {}
		for i = 1, 33 do t[i] = i end
		t[70] = 70
		assert(table.maxn(t) == 70)
	`); err != nil {
		t.Fatal(err)
	}

	MaxArrayIndex = 70
	if err := L.DoString(`
		local m, v = table.maxn(t), rawget(t, 70)
		assert(v == 70, "expected rawget(t, 70) == 70, got " .. tostring(v))
		assert(m == 70, "expected table.maxn(t) == 70 after lowering MaxArrayIndex, got " .. tostring(m))
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTypedArrayMaxNHashBeyondArrayLimit(t *testing.T) {
	origMax := MaxArrayIndex
	defer func() { MaxArrayIndex = origMax }()

	L := NewState()
	defer L.Close()

	// Keys inserted while >= MaxArrayIndex stay excluded from MaxN (matching upstream TestTableRawSetInt),
	// whereas array-eligible keys spilled to hash survive subsequent lowering of MaxArrayIndex.
	MaxArrayIndex = 200
	if err := L.DoString(`
		t = { 1, 2, 3 }
		t[100] = "eligible_spilled"
		t[100000] = "above_limit"
		t[100.5] = "frac"
		t[-50] = "neg"
		t[0] = "zero"
		assert(table.maxn(t) == 100, "expected 100, got " .. tostring(table.maxn(t)))
	`); err != nil {
		t.Fatal(err)
	}
	MaxArrayIndex = 32
	if err := L.DoString(`
		assert(table.maxn(t) == 100, "expected eligible spilled key 100 to survive limit drop, got " .. tostring(table.maxn(t)))
		t[100] = nil
		assert(table.maxn(t) == 3, "expected 3 after deleting 100, got " .. tostring(table.maxn(t)))
		-- Re-inserting 100 while MaxArrayIndex == 32 must not inherit stale eligibility.
		t[100] = "now_above_limit"
		assert(table.maxn(t) == 3, "expected 3 after reinserting 100 above limit, got " .. tostring(table.maxn(t)))
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTypedArrayMaxNAfterCapacityTrim(t *testing.T) {
	origMax := MaxArrayIndex
	defer func() { MaxArrayIndex = origMax }()

	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		t = {}
		for i = 1, 1025 do t[i] = i end
		-- Auto-grown cap is 2048; t[5000] goes to hash.
		t[5000] = 5000
		for i = 101, 1025 do t[i] = nil end
		-- Upgrade Num -> Any triggers auto-grown capacity trim while keeping hash key 5000.
		t[1] = "upgrade"
	`); err != nil {
		t.Fatal(err)
	}
	MaxArrayIndex = 200
	if err := L.DoString(`
		assert(table.maxn(t) == 5000, "expected 5000 after trim and limit change, got " .. tostring(table.maxn(t)))
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTypedArraySetListAdditionOverflow(t *testing.T) {
	origFPF := FieldsPerFlush
	defer func() { FieldsPerFlush = origFPF }()

	L := NewState()
	defer L.Close()

	// 1. Compiled 51-element constructor with FieldsPerFlush raised to math.MaxInt.
	var sb strings.Builder
	sb.WriteString("make51 = function() return {")
	for i := 1; i <= 51; i++ {
		if i > 1 {
			sb.WriteByte(',')
		}
		sb.WriteString("77")
	}
	sb.WriteString("} end")
	if err := L.DoString(sb.String()); err != nil {
		t.Fatal(err)
	}
	FieldsPerFlush = math.MaxInt
	err := L.DoString("res51 = make51()")
	if err == nil || !strings.Contains(err.Error(), "table constructor index overflow") {
		t.Fatalf("expected runtime SETLIST addition overflow error, got %v", err)
	}
	FieldsPerFlush = origFPF

	// 2. Variadic tail (B == 0) runtime addition overflow must raise error and restore reg.top.
	if err := L.DoString(`
		local function ret5() return 1, 2, 3, 4, 5 end
		function makeVar()
			return { 1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,
			         21,22,23,24,25,26,27,28,29,30,31,32,33,34,35,36,37,38,39,40,
			         41,42,43,44,45,46,47,48,49,50, ret5() }
		end
	`); err != nil {
		t.Fatal(err)
	}
	FieldsPerFlush = math.MaxInt - 2
	topBefore := L.GetTop()
	err = L.DoString("makeVar()")
	FieldsPerFlush = origFPF
	if err == nil || !strings.Contains(err.Error(), "table constructor index overflow") {
		t.Fatalf("expected variadic SETLIST addition overflow error, got %v", err)
	}
	if L.GetTop() != topBefore {
		t.Fatalf("stack top leaked after SETLIST overflow: got %d, want %d", L.GetTop(), topBefore)
	}
}

func TestTypedArrayUnpackAfterDirtyRegisters(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		local function dirty()
			local a, b, c, d, e, f, g, h = {}, "s1", {}, "s2", {}, "s3", {}, "s4"
			return a, b, c, d, e, f, g, h
		end
		local function checkUnpack(arr, n)
			dirty()
			local t = { unpack(arr, 1, n) }
			for i = 1, n do
				assert(t[i] == arr[i], "unpack mismatch at " .. i)
			end
		end
		local numArr = {}
		local boolArr = {}
		local anyArr = {}
		for i = 1, 35 do
			numArr[i] = i * 2.5
			boolArr[i] = (i % 2 == 0)
			anyArr[i] = "v" .. i
		end
		numArr[10] = nil
		boolArr[11] = nil
		for _, n in ipairs({ 1, 3, 4, 5, 7, 15, 35 }) do
			checkUnpack(numArr, n)
			checkUnpack(boolArr, n)
			checkUnpack(anyArr, n)
		end
	`); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
}

func TestTypedArrayMetaIndexHoleFastPath(t *testing.T) {
	L := NewState()
	defer L.Close()

	if err := L.DoString(`
		-- 1. __index function on Num/Bool/Any holes via both OP_GETTABLE and OP_GETTABLEI.
		local calls = 0
		local mtFn = { __index = function(tbl, k) calls = calls + 1; return k * 10 end }
		local tn = setmetatable({ 1, 2, 3, 4 }, mtFn); tn[2] = nil
		local tb = setmetatable({ true, false, true, false }, mtFn); tb[2] = nil
		local ta = setmetatable({ "a", "b", "c", "d" }, mtFn); ta[2] = nil
		local k = 2
		assert(tn[2] == 20 and tn[k] == 20 and tn[10] == 100)
		assert(tb[2] == 20 and tb[k] == 20)
		assert(ta[2] == 20 and ta[k] == 20)
		assert(calls == 7)

		-- 2. __index table chain.
		local base = { [2] = 222 }
		local mid = setmetatable({}, { __index = base })
		local leaf = setmetatable({ 1, 2, 3 }, { __index = mid })
		leaf[2] = nil
		assert(leaf[2] == 222 and leaf[k] == 222)

		-- 3. Self-referential __index cycle still enforces MaxTableGetLoop.
		local cyc = { 1, 2, 3 }
		cyc[2] = nil
		setmetatable(cyc, { __index = cyc })
		local ok = pcall(function() return cyc[2] end)
		assert(not ok, "expected recursion error on cyclic __index")
		local ok2 = pcall(function() return cyc[k] end)
		assert(not ok2, "expected recursion error on cyclic __index dynamic key")
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTypedArrayUnpackExternalProtoStalePointer(t *testing.T) {
	L := NewState()
	defer L.Close()

	L.SetGlobal("nothing", L.NewFunction(func(L *LState) int { return 0 }))

	// Hand-crafted FunctionProto: CALL R2 1 0 shrinks reg.top to R2, NEWTABLE writes
	// a table pointer into R2 without extending reg.top, then CALL R0 2 2 runs unpack(input)
	// whose first result lands at R2. Unpack must clear the stale pointer on both Num and Bool.
	fp := &FunctionProto{
		NumUsedRegisters: 4,
		Constants:        []LValue{LString("unpack"), LString("input"), LString("nothing")},
		Code: []uint32{
			opCreateABx(OP_GETGLOBAL, 0, 0),
			opCreateABx(OP_GETGLOBAL, 1, 1),
			opCreateABx(OP_GETGLOBAL, 2, 2),
			opCreateABC(OP_CALL, 2, 1, 0),
			opCreateABC(OP_NEWTABLE, 2, 0, 0),
			opCreateABC(OP_CALL, 0, 2, 2),
			opCreateABC(OP_RETURN, 0, 2, 0),
		},
	}
	fn := L.NewFunctionFromProto(fp)

	cases := []struct {
		name      string
		setup     string
		wantBits  uint64
		wantValue LValue
	}{
		{"num", "input = { 7 }", math.Float64bits(7), LNumber(7)},
		{"bool", "input = { true }", tagTrue, LTrue},
	}
	for _, tc := range cases {
		if err := L.DoString(tc.setup); err != nil {
			t.Fatalf("%s setup: %v", tc.name, err)
		}
		L.Push(fn)
		if err := L.PCall(0, 1, nil); err != nil {
			t.Fatalf("%s PCall: %v", tc.name, err)
		}
		raw := L.reg.GetV(L.reg.Top() - 1)
		got := L.Get(-1)
		L.Pop(1)
		if raw.ptr != nil || raw.bits != tc.wantBits {
			t.Fatalf("%s: corrupted tvalue after unpack: ptr=%v bits=0x%x (want ptr=nil bits=0x%x)",
				tc.name, raw.ptr, raw.bits, tc.wantBits)
		}
		if got != tc.wantValue {
			t.Fatalf("%s: got %v (%T), want %v", tc.name, got, got, tc.wantValue)
		}
	}
}

func TestTypedArrayMaxNOverwritePreservesInitialEligibility(t *testing.T) {
	origMax := MaxArrayIndex
	defer func() { MaxArrayIndex = origMax }()

	L := NewState()
	defer L.Close()

	MaxArrayIndex = 32
	tb := L.CreateTable(0, 0)
	tb.RawSetInt(100, LNumber(7))
	if got := tb.MaxN(); got != 0 {
		t.Fatalf("initial MaxN = %d, want 0", got)
	}

	// Temporarily raise MaxArrayIndex and overwrite existing live key with the same value.
	MaxArrayIndex = 200
	if got := tb.MaxN(); got != 100 {
		t.Fatalf("raised MaxN = %d, want 100", got)
	}
	tb.RawSetInt(100, LNumber(7))

	// Lowering MaxArrayIndex back must not retain eligibility from the same-key overwrite.
	MaxArrayIndex = 32
	if got := tb.MaxN(); got != 0 {
		t.Fatalf("MaxN after overwrite and lower = %d, want 0", got)
	}
}

func TestTypedArrayFieldsPerFlushCompileGuard(t *testing.T) {
	origFPF := FieldsPerFlush
	defer func() { FieldsPerFlush = origFPF }()

	L := NewState()
	defer L.Close()

	for _, bad := range []int{0, -1} {
		FieldsPerFlush = bad
		if _, err := L.LoadString("return { 1 }"); err == nil || !strings.Contains(err.Error(), "FieldsPerFlush") {
			t.Fatalf("FieldsPerFlush=%d: expected compile error for array table, got %v", bad, err)
		}
		// Empty and hash-only tables do not emit OP_SETLIST and must still compile cleanly.
		if _, err := L.LoadString("return {}, { a = 1 }"); err != nil {
			t.Fatalf("FieldsPerFlush=%d: unexpected error on non-array tables: %v", bad, err)
		}
	}
}
