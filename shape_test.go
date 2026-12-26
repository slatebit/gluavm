package lua

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestShapeStructSizes(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		if got := unsafe.Sizeof(LTable{}); got != 112 {
			t.Fatalf("LTable size = %d, want 112", got)
		}
		if got := unsafe.Sizeof(fieldIC{}); got != 32 {
			t.Fatalf("fieldIC size = %d, want 32", got)
		}
		if got := unsafe.Sizeof(shapeStorage4{}); got > 112 {
			t.Fatalf("shapeStorage4 size = %d, want <= 112", got)
		}
		if got := unsafe.Sizeof(shapeStorage8{}); got > 176 {
			t.Fatalf("shapeStorage8 size = %d, want <= 176", got)
		}
		if got := unsafe.Sizeof(shapeStorage16{}); got > 320 {
			t.Fatalf("shapeStorage16 size = %d, want <= 320", got)
		}
		if got := unsafe.Sizeof(shapeStorage32{}); got > 576 {
			t.Fatalf("shapeStorage32 size = %d, want <= 576", got)
		}
	}
}

func TestShapeRecordModesAndSharedLayout(t *testing.T) {
	L := NewState()
	defer L.Close()

	// Verify Path A (all-const), Path B (simple dynamic including empty child table),
	// shared shapeID across separate constructors/functions, and negative zero preservation.
	err := L.DoString(`
		local DAYS = 365.24
		local function makeA(v)
			return { x = 1.5, y = -2.5, z = v * DAYS, child = {} }
		end
		local function makeB(v)
			return { x = 3.0, y = 4.0, z = v + 1, child = {} }
		end
		t1 = makeA(2)
		t2 = makeB(5)
		c1 = { a = 1, b = "hi", c = true, d = false, e = nil }
		c2 = { a = 9, b = "yo", c = false, d = true, e = 10 }
		assert(t1.x == 1.5 and t1.y == -2.5 and t1.z == 2 * DAYS and type(t1.child) == "table")
		assert(t2.x == 3.0 and t2.y == 4.0 and t2.z == 6 and type(t2.child) == "table")
		assert(c1.a == 1 and c1.b == "hi" and c1.c == true and c1.d == false and c1.e == nil)
		assert(c2.a == 9 and c2.b == "yo" and c2.c == false and c2.d == true and c2.e == 10)
	`)
	if err != nil {
		t.Fatal(err)
	}

	// Verify +0.0 and -0.0 stay distinct in two independent constant pools (both insertion orders).
	if err := L.DoString(`
		local posZero = 0
		local negz = { z = -0.0 }
		assert(1 / posZero > 0 and 1 / posZero == 1 / 0, "positive zero signbit lost (order 1)")
		assert(1 / negz.z < 0 and 1 / negz.z == -1 / 0, "negative zero signbit lost (order 1)")
	`); err != nil {
		t.Fatal(err)
	}
	if err := L.DoString(`
		local negz = { z = -0.0 }
		local posZero = 0
		assert(1 / negz.z < 0 and 1 / negz.z == -1 / 0, "negative zero signbit lost (order 2)")
		assert(1 / posZero > 0 and 1 / posZero == 1 / 0, "positive zero signbit lost (order 2)")
	`); err != nil {
		t.Fatal(err)
	}

	t1 := L.GetGlobal("t1").(*LTable)
	t2 := L.GetGlobal("t2").(*LTable)
	c1 := L.GetGlobal("c1").(*LTable)
	c2 := L.GetGlobal("c2").(*LTable)
	if t1.record == nil || t2.record == nil {
		t.Fatalf("expected t1 and t2 to be Shape-backed")
	}
	if t1.record.shapeID == 0 || t1.record.shapeID != t2.record.shapeID {
		t.Fatalf("expected t1 and t2 to share shapeID, got %d vs %d", t1.record.shapeID, t2.record.shapeID)
	}
	if c1.record == nil || c2.record == nil {
		t.Fatalf("expected c1 and c2 to be Shape-backed")
	}
	if c1.record.shapeID == 0 || c1.record.shapeID != c2.record.shapeID {
		t.Fatalf("expected c1 and c2 to share shapeID, got %d vs %d", c1.record.shapeID, c2.record.shapeID)
	}
	if c1.hashCount != 4 || c2.hashCount != 5 {
		t.Fatalf("unexpected hashCount: c1=%d c2=%d", c1.hashCount, c2.hashCount)
	}
}

func TestShapeMetatableAndNomm(t *testing.T) {
	L := NewState()
	defer L.Close()

	// All 8 fast metamethods on Shape metatables: init (const + nil), overwrite, delete, restore, degrade.
	err := L.DoString(`
		local log = {}
		local idx1 = { fallback = 100 }
		local function fnEq(a, b) return a.id == b.id end
		local function fnLen(a) return a.n end
		local function fnCall(a, x) return a.id + x end
		local function fnToStr(a) return "id=" .. a.id end
		local function fnAdd(a, b) return a.id + b.id end
		local function fnSub(a, b) return a.id - b.id end
		shapeMT = {
			__index = idx1,
			__newindex = nil,
			__eq = fnEq,
			__len = fnLen,
			__call = fnCall,
			__tostring = fnToStr,
			__add = fnAdd,
			__sub = fnSub,
		}
		shapeO1 = setmetatable({ id = 10, n = 7, opt = nil }, shapeMT)
		shapeO2 = setmetatable({ id = 10, n = 7, opt = nil }, shapeMT)
	`)
	if err != nil {
		t.Fatal(err)
	}
	shapeMT := L.GetGlobal("shapeMT").(*LTable)
	if shapeMT.record == nil {
		t.Fatalf("expected shapeMT to be Shape-backed")
	}
	if L.GetGlobal("shapeO1").(*LTable).record == nil {
		t.Fatalf("expected shapeO1 to be Shape-backed")
	}

	err = L.DoString(`
		local log = {}
		local mt = shapeMT
		local o1 = shapeO1
		local o2 = shapeO2

		assert(o1.id == 10)
		assert(o1.fallback == 100)
		assert(o1 == o2)
		assert(#o1 == 7)
		assert(o1(5) == 15)
		assert(tostring(o1) == "id=10")
		assert(o1 + o2 == 20)
		assert(o1 - o2 == 0)

		-- Initially __newindex is nil, so writing to opt and absent key succeeds raw.
		o1.opt = 55
		assert(o1.opt == 55)

		-- Activate __newindex on Shape metatable (restoring from initial nil!).
		mt.__newindex = function(self, k, v)
			log[#log + 1] = k .. "=" .. tostring(v)
		end
		-- Existing live field overwrite must NOT fire __newindex.
		o1.id = 20
		assert(o1.id == 20 and #log == 0)
		-- Existing live field delete must NOT fire __newindex.
		o1.opt = nil
		assert(o1.opt == nil and #log == 0)
		-- Writing to tombstoned slot MUST fire __newindex.
		o1.opt = 88
		assert(o1.opt == nil and #log == 1 and log[1] == "opt=88")
		-- Writing nil to absent key MUST fire __newindex.
		o1.absent = nil
		assert(#log == 2 and log[2] == "absent=nil")

		-- Delete __index and verify nomm catches it, then restore __index.
		mt.__index = nil
		assert(o1.fallback == nil)
		mt.__index = { fallback = 200 }
		assert(o1.fallback == 200)

		-- In-place overwrite of __index (non-nil -> non-nil) must take effect immediately.
		mt.__index = { fallback = 300 }
		assert(o1.fallback == 300)

		-- Delete __len, __add, __sub, __tostring and verify fallback / restore.
		mt.__len = nil
		assert(#o1 == 0)
		mt.__len = function(a) return a.n + 1 end
		assert(#o1 == 8)

		mt.__tostring = nil
		assert(tostring(o1):sub(1, 6) == "table:")
		mt.__tostring = function(a) return "v2=" .. a.id end
		assert(tostring(o1) == "v2=20")

		-- Still Shape-backed before adding an unknown key.
		assert(o1.fallback == 300)
	`)
	if err != nil {
		t.Fatal(err)
	}
	if shapeMT.record == nil {
		t.Fatalf("expected shapeMT to remain Shape-backed before degradation")
	}
	if err := L.DoString(`
		-- Degrade Shape metatable to Dictionary by adding an unknown key and re-verify.
		shapeMT.extra = 1
		shapeMT.__index = { fallback = 400 }
		assert(shapeO1.fallback == 400)
		shapeMT.__index = nil
		assert(shapeO1.fallback == nil)
	`); err != nil {
		t.Fatal(err)
	}
	if shapeMT.record != nil {
		t.Fatalf("expected shapeMT to degrade to Dictionary after adding unknown key")
	}

	// External Go direct mutation of exported LTable.Metatable field.
	if err := L.DoString(`
		directObj = { x = 11, y = 22 }
		function readX(o) return o.x end
		function readZ(o) return o.z end
		for i = 1, 5 do
			assert(readX(directObj) == 11)
			assert(readZ(directObj) == nil)
		end
	`); err != nil {
		t.Fatal(err)
	}
	obj := L.GetGlobal("directObj").(*LTable)
	if obj.record == nil {
		t.Fatalf("expected directObj to be Shape-backed")
	}
	mt := L.NewTable()
	idxTbl := L.NewTable()
	idxTbl.RawSetString("x", LNumber(999))
	idxTbl.RawSetString("z", LNumber(777))
	mt.RawSetString("__index", idxTbl)
	obj.Metatable = mt // direct exported field mutation bypassing SetMetatable

	if err := L.DoString(`
		-- Own live field still shadows __index.
		assert(readX(directObj) == 11)
		-- Missing field immediately sees directly assigned metatable.
		assert(readZ(directObj) == 777)
		-- Deleting own field immediately falls through to __index.
		directObj.x = nil
		assert(readX(directObj) == 999)
	`); err != nil {
		t.Fatal(err)
	}
}

func TestShapeEverLiveAndIteration(t *testing.T) {
	L := NewState()
	defer L.Close()

	// everLive distinguishes initial nil vs deleted tombstone, plus array+shape+removedHigh,
	// pairs/next/debug.setlocal, large slotMap (>8 fields), empty string & NUL keys.
	err := L.DoString(`
		-- 1. Initial nil vs deleted tombstone in next()
		local tInit = { a = nil, b = 2 }
		assert(next(tInit, "a") == nil, "initial nil key must not act as tombstone")
		local k1, v1 = next(tInit, nil)
		assert(k1 == "b" and v1 == 2)

		local tDel = { a = 1, b = 2, c = 3 }
		tDel.a = nil
		local kn, vn = next(tDel, "a")
		assert(kn == "b" and vn == 2, "deleted key must act as tombstone for next()")

		-- 2. pairs deleting current key, deleting another key, overwriting
		local tLoop = { a = 1, b = 2, c = 3, d = 4 }
		local seen = {}
		local count = 0
		for k, v in pairs(tLoop) do
			assert(not seen[k], "duplicate visit of " .. tostring(k))
			seen[k] = v
			count = count + 1
			if k == "a" then
				tLoop.a = nil
				tLoop.c = nil
				tLoop.d = 40
			end
		end
		assert(count == 3 and seen.a == 1 and seen.b == 2 and seen.c == nil and seen.d == 40)

		-- 3. Hybrid array + shape + table.remove + removedHigh
		local hm = { x = 10, y = 20 }
		hm[1] = 100
		hm[2] = 200
		hm[3] = 300
		local order = {}
		for k, v in pairs(hm) do
			order[#order + 1] = tostring(k) .. ":" .. tostring(v)
		end
		assert(#order == 5)

		table.remove(hm)
		table.remove(hm)
		hm.x = 11
		local hk, hv = next(hm, 3)
		assert(hk == "x" and hv == 11, "removedHigh continuation into shape failed: " .. tostring(hk))

		-- 4. Writing nil to absent key (string or non-string) must not degrade shape or break removedHigh
		hm.nonexistent = nil
		hm[true] = nil
		hm[999999] = nil
		local hk2, hv2 = next(hm, 3)
		assert(hk2 == "x" and hv2 == 11)

		-- 5. debug.setlocal replacing iterator mid-pairs on Shape table
		local function testSetLocal()
			local td = { alpha = 1, beta = 2 }
			local switchedKey
			local function customIter(_, k) switchedKey = k end
			for k, v in pairs(td) do
				debug.setlocal(1, 4, customIter)
			end
			assert(switchedKey == "alpha", "expected real string key, got " .. tostring(switchedKey))
		end
		testSetLocal()

		-- 6. Large shapes (depth 9, 16, 32) exercising slotMap, empty string, and NUL keys
		local big16 = {
			[""] = 1, ["a\0b"] = 2, ["a\0c"] = 3, k4 = 4,
			k5 = 5, k6 = 6, k7 = 7, k8 = 8,
			k9 = 9, k10 = 10, k11 = 11, k12 = 12,
			k13 = 13, k14 = 14, k15 = 15, k16 = 16,
		}
		assert(big16[""] == 1 and big16["a\0b"] == 2 and big16["a\0c"] == 3 and big16.k16 == 16)
		assert(big16.missing == nil and big16["a\0d"] == nil)

		local big32 = {
			f1=1, f2=2, f3=3, f4=4, f5=5, f6=6, f7=7, f8=8,
			f9=9, f10=10, f11=11, f12=12, f13=13, f14=14, f15=15, f16=16,
			f17=17, f18=18, f19=19, f20=20, f21=21, f22=22, f23=23, f24=24,
			f25=25, f26=26, f27=27, f28=28, f29=29, f30=30, f31=31, f32=32,
		}
		local sum32 = 0
		for _, v in pairs(big32) do sum32 = sum32 + v end
		assert(sum32 == 528 and big32.missing == nil)
	`)
	if err != nil {
		t.Fatal(err)
	}

	// Verify ForEach safely finishes when callback triggers toDictionary() mid-iteration.
	if err := L.DoString(`feTbl = { a = 1, b = 2, c = 3, d = 4 }`); err != nil {
		t.Fatal(err)
	}
	feTbl := L.GetGlobal("feTbl").(*LTable)
	if feTbl.record == nil {
		t.Fatalf("expected feTbl to be Shape-backed")
	}
	visited := make(map[string]int)
	feTbl.ForEach(func(k, v LValue) {
		ks := string(k.(LString))
		visited[ks]++
		if ks == "a" {
			// Trigger toDictionary() mid-ForEach.
			feTbl.RawSetString("extra", LNumber(99))
			if feTbl.record != nil {
				t.Errorf("expected feTbl to degrade to dictionary on unknown key")
			}
		}
	})
	for _, want := range []string{"a", "b", "c", "d"} {
		if visited[want] != 1 {
			t.Fatalf("ForEach visited %q %d times, want 1 (all=%v)", want, visited[want], visited)
		}
	}
}

func TestShapePolymorphicICAndDictCoexistence(t *testing.T) {
	L := NewState()
	defer L.Close()

	err := L.DoString(`
		local function getX(o) return o.x end
		local function setX(o, v) o.x = v end

		-- 1-way mono across 5 instances
		local mono = {
			{ x = 1, y = 2 },
			{ x = 2, y = 3 },
			{ x = 3, y = 4 },
			{ x = 4, y = 5 },
			{ x = 5, y = 6 },
		}
		for round = 1, 10 do
			for i = 1, 5 do
				setX(mono[i], getX(mono[i]) + 1)
			end
		end
		assert(mono[1].x == 11 and mono[5].x == 15)

		-- 2-way poly (x at slot 0 vs slot 2)
		local sA = { x = 10, y = 20 }
		local sB = { a = 1, b = 2, x = 30 }
		local sum = 0
		for i = 1, 20 do
			sum = sum + getX(sA) + getX(sB)
			setX(sA, getX(sA) + 1)
			setX(sB, getX(sB) + 2)
		end
		assert(sA.x == 30 and sB.x == 70)

		-- 3-way poly + Dictionary coexistence at the exact same PC
		local sC = { p = 1, q = 2, r = 3, x = 100 }
		local dict = {}
		dict.x = 200
		for i = 1, 10 do
			assert(getX(sA) == 30)
			assert(getX(sB) == 70)
			assert(getX(sC) == 100)
			assert(getX(dict) == 200)
		end

		-- Optional nil fields: live fields still hit IC, nil field misses cleanly
		local mt = { __index = { target = "fallback" } }
		local e1 = setmetatable({ x = 10, y = 20, target = nil }, mt)
		local e2 = setmetatable({ x = 30, y = 40, target = "boss" }, mt)
		local function step(e)
			e.x = e.x + 1
			return e.x, e.target
		end
		for i = 1, 5 do
			local x1, t1 = step(e1)
			local x2, t2 = step(e2)
			assert(x1 == 10 + i and t1 == "fallback")
			assert(x2 == 30 + i and t2 == "boss")
		end
	`)
	if err != nil {
		t.Fatal(err)
	}

	// Ensure shared emptyFieldIC was never mutated.
	for i := range emptyFieldIC {
		if emptyFieldIC[i] != (fieldIC{}) {
			t.Fatalf("emptyFieldIC[%d] was mutated: %+v", i, emptyFieldIC[i])
		}
	}
}

func TestShapeCompilerBoundaries(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Register-pressure counterexample: 148 locals + 32 fields + 80-arg math.max call.
	{
		var sb strings.Builder
		sb.WriteString("local ")
		for i := 1; i <= 148; i++ {
			if i > 1 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, "v%d", i)
		}
		sb.WriteString(" = 1\nreturn {\n")
		for i := 1; i <= 31; i++ {
			fmt.Fprintf(&sb, "  k%d = 1,\n", i)
		}
		sb.WriteString("  k32 = math.max(")
		for i := 1; i <= 80; i++ {
			if i > 1 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, "%d", i)
		}
		sb.WriteString(")\n}\n")
		if err := L.DoString(sb.String()); err != nil {
			t.Fatalf("148-local + 32-field + 80-arg table literal failed to compile/run: %v", err)
		}
		res := L.Get(-1).(*LTable)
		if res.RawGetString("k32") != LNumber(80) {
			t.Fatalf("expected k32 == 80, got %v", res.RawGetString("k32"))
		}
		L.Pop(1)
	}

	// 2. Self-aliasing assignment (shouldmove): v = {x = v}
	if err := L.DoString(`
		local v = 42
		v = { x = v, y = v + 1 }
		assert(v.x == 42 and v.y == 43)
	`); err != nil {
		t.Fatal(err)
	}

	// 3. debug.getlocal observing half-constructed table across direct calls AND implicit
	// metamethods (__index, __add, __unm), while still producing Shape-backed tables via recModeEmpty.
	for _, tc := range []struct {
		name string
		expr string
	}{
		{"call", "observe()"},
		{"__index", "obj.key"},
		{"__add", "obj + 1"},
		{"__unm", "-obj"},
	} {
		src := fmt.Sprintf(`
			local observedVal
			local function observe()
				local _, tbl = debug.getlocal(2, 1)
				if type(tbl) == "table" and rawget(tbl, "x") == 1234 then
					observedVal = tbl.x
					tbl.x = 777
				end
				return 42
			end
			local obj = setmetatable({}, {
				__index = observe,
				__add = observe,
				__unm = observe,
			})
			local function make()
				return { x = 1234, y = %s }
			end
			local t = make()
			assert(observedVal == 1234, "%s: expected observe() to see 1234, got " .. tostring(observedVal))
			assert(t.x == 777 and t.y == 42, "%s: expected (777,42), got (" .. tostring(t.x) .. "," .. tostring(t.y) .. ")")
			return t
		`, tc.expr, tc.name, tc.name)
		if err := L.DoString(src); err != nil {
			t.Fatalf("reentrancy case %s failed: %v", tc.name, err)
		}
		res := L.Get(-1).(*LTable)
		L.Pop(1)
		if res.record == nil {
			t.Fatalf("reentrancy case %s: expected result table to be Shape-backed", tc.name)
		}
	}

	// 4. >256 constants + OP_SELF C == A+1 alias on an actual Shape-backed receiver.
	{
		var sb strings.Builder
		sb.WriteString("local dummy = 0\n")
		for i := 0; i < 270; i++ {
			fmt.Fprintf(&sb, "dummy = %d\n", i)
		}
		sb.WriteString(`
			local function get(self) return self.val end
			local o = { val = 99, get = get }
			local items = { o }
			return items[1]:get(), o
		`)
		fn, err := L.LoadString(sb.String())
		if err != nil {
			t.Fatal(err)
		}
		foundAliasSelf := false
		for _, inst := range fn.Proto.Code {
			if opGetOpCode(inst) == OP_SELF {
				a := opGetArgA(inst)
				c := opGetArgC(inst)
				if !opIsK(c) && c == a+1 {
					foundAliasSelf = true
					break
				}
			}
		}
		if !foundAliasSelf {
			t.Fatalf("expected compiled OP_SELF with non-K C == A+1")
		}
		L.Push(fn)
		if err := L.PCall(0, 2, nil); err != nil {
			t.Fatal(err)
		}
		r := L.ToNumber(-2)
		oTbl := L.Get(-1).(*LTable)
		L.Pop(2)
		if r != 99 {
			t.Fatalf("OP_SELF >256 const alias returned %v, want 99", r)
		}
		if oTbl.record == nil {
			t.Fatalf("expected OP_SELF receiver to remain Shape-backed")
		}
	}

	// 5. Actual Shape-backed table as function environment via setfenv (OP_GETGLOBAL / OP_SETGLOBAL).
	if err := L.DoString(`
		local ass = assert
		shapeEnv = { g = 10, h = 20, assert = ass }
	`); err != nil {
		t.Fatal(err)
	}
	shapeEnv := L.GetGlobal("shapeEnv").(*LTable)
	if shapeEnv.record == nil {
		t.Fatalf("expected shapeEnv to be Shape-backed")
	}
	if err := L.DoString(`
		local env = shapeEnv
		local function runEnv()
			g = g + h
			h = h + 1
			return g, h
		end
		setfenv(runEnv, env)
		for i = 1, 5 do
			local gv, hv = runEnv()
			assert(gv == env.g and hv == env.h)
		end
		assert(env.g == 120 and env.h == 25)
	`); err != nil {
		t.Fatal(err)
	}
	if shapeEnv.record == nil {
		t.Fatalf("expected shapeEnv to remain Shape-backed during existing-key global reads/writes")
	}
	if err := L.DoString(`
		local env = shapeEnv
		local function addNew()
			g = nil
			fresh = 555
			return g, fresh
		end
		setfenv(addNew, env)
		local gv, fv = addNew()
		assert(gv == nil and fv == 555 and env.fresh == 555)
	`); err != nil {
		t.Fatal(err)
	}
	if shapeEnv.record != nil {
		t.Fatalf("expected shapeEnv to degrade cleanly after adding unknown global")
	}

	// 6. Batch cap <= 8 prevents 32-field dynamic literals from bloating NumUsedRegisters
	// and causing registry overflow on a tight 128-slot LState.
	{
		Lsmall := NewState(Options{
			RegistrySize:  128,
			CallStackSize: 128,
			SkipOpenLibs:  true,
		})
		defer Lsmall.Close()
		var sb strings.Builder
		sb.WriteString("local ")
		for i := 1; i <= 100; i++ {
			if i > 1 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, "v%d", i)
		}
		sb.WriteString(" = 1\nreturn {\n")
		for i := 1; i <= 32; i++ {
			fmt.Fprintf(&sb, "  k%d = v1,\n", i)
		}
		sb.WriteString("}\n")
		fn, err := Lsmall.LoadString(sb.String())
		if err != nil {
			t.Fatalf("100-local + 32-field compile failed: %v", err)
		}
		if fn.Proto.NumUsedRegisters > 110 {
			t.Fatalf("32-field dynamic record bloated NumUsedRegisters to %d (want <= 110)", fn.Proto.NumUsedRegisters)
		}
		Lsmall.Push(fn)
		if err := Lsmall.PCall(0, 1, nil); err != nil {
			t.Fatalf("100-local + 32-field execution overflowed 128-slot registry: %v", err)
		}
		res := Lsmall.Get(-1).(*LTable)
		if res.record == nil || res.RawGetString("k32") != LNumber(1) {
			t.Fatalf("expected 32-field dynamic record to stay Shape-backed via recModeEmpty")
		}
		Lsmall.Pop(1)
	}

	// 7. B2 (recModeEmpty) constructor must NOT allocate a private 8 KiB IC on a fresh coroutine.
	{
		co, _ := L.NewThread()
		fn, err := co.LoadString(`
			local v = 10
			return { x = v, y = v + 1, z = v + 2 }
		`)
		if err != nil {
			t.Fatal(err)
		}
		st, err, vals := L.Resume(co, fn)
		if err != nil || st != ResumeOK || len(vals) != 1 {
			t.Fatalf("unexpected resume: st=%v err=%v", st, err)
		}
		if co.ic != &emptyFieldIC {
			t.Fatalf("B2 constructor unexpectedly allocated private 8 KiB fieldIC on fresh coroutine")
		}
		if vals[0].(*LTable).record == nil {
			t.Fatalf("expected B2 constructor result to be Shape-backed")
		}
	}

	// 8. Shape setfenv global reads/writes populate Shape IC via opGetGlobalShapeV/opSetGlobalShapeV
	// and respect metatables on Shape env.
	{
		Lenv := NewState()
		defer Lenv.Close()
		err := Lenv.DoString(`
			local fb = { extra = 77 }
			local mt = { __index = fb }
			envRec = setmetatable({ gx = 1, gy = 2, gz = 3 }, mt)
			function runEnv()
				for i = 1, 50 do
					gx = gx + gy
					gy = gy + gz
					gz = gz + 1
				end
				return gx + extra
			end
			setfenv(runEnv, envRec)
			envSum = runEnv()
		`)
		if err != nil {
			t.Fatal(err)
		}
		envRec := Lenv.GetGlobal("envRec").(*LTable)
		if envRec.record == nil {
			t.Fatalf("expected envRec to stay Shape-backed")
		}
		if got := Lenv.GetGlobal("envSum"); got != LNumber(23453) {
			t.Fatalf("envSum = %v, want 23453", got)
		}
		if got := envRec.RawGetString("gx"); got != LNumber(23376) {
			t.Fatalf("envRec.gx = %v, want 23376", got)
		}
		if got := envRec.RawGetString("gy"); got != LNumber(1377) {
			t.Fatalf("envRec.gy = %v, want 1377", got)
		}
		if got := envRec.RawGetString("gz"); got != LNumber(53) {
			t.Fatalf("envRec.gz = %v, want 53", got)
		}
		runProto := Lenv.GetGlobal("runEnv").(*LFunction).Proto
		getICs, setICs := 0, 0
		for i := range Lenv.ic {
			ic := &Lenv.ic[i]
			if (ic.data&icFlagShape) != 0 && ic.protoID == runProto.icID && ic.a == envRec.record.shapeID {
				inst := runProto.Code[ic.pc-1]
				switch opGetOpCode(inst) {
				case OP_GETGLOBAL:
					getICs++
				case OP_SETGLOBAL:
					setICs++
				}
			}
		}
		if getICs == 0 || setICs == 0 {
			t.Fatalf("expected both OP_GETGLOBAL (%d) and OP_SETGLOBAL (%d) Shape IC entries for setfenv Shape table", getICs, setICs)
		}
	}

	// 9. Per-FunctionProto RecordLayout deduplication prevents config-table metadata bloat.
	{
		var sb strings.Builder
		sb.WriteString("local q = 7\nlocal out = {\n")
		for i := 0; i < 50; i++ {
			sb.WriteString("  { x = 1, y = 2, z = 3 },\n")
		}
		for i := 0; i < 50; i++ {
			sb.WriteString("  { x = q, y = 2, z = q },\n")
		}
		for i := 0; i < 50; i++ {
			sb.WriteString("  { x = q, y = 2, z = q + 1 },\n")
		}
		sb.WriteString("  { x = 99, y = 2, z = 3 },\n")
		sb.WriteString("}\nreturn out\n")

		fn, err := L.LoadString(sb.String())
		if err != nil {
			t.Fatal(err)
		}
		// 50 identical Const -> 1, 50 identical Batch -> 1, 50 identical Empty -> 1, 1 distinct Const -> 1 => 4 total.
		if got := len(fn.Proto.RecordLayouts); got != 4 {
			t.Fatalf("expected 4 deduplicated RecordLayouts, got %d", got)
		}
		if got := len(fn.Proto.recordSpecs); got != 4 {
			t.Fatalf("expected 4 deduplicated recordSpecs, got %d", got)
		}
		L.Push(fn)
		if err := L.PCall(0, 1, nil); err != nil {
			t.Fatal(err)
		}
		out := L.Get(-1).(*LTable)
		L.Pop(1)
		if out.RawGetInt(1).(*LTable).RawGetString("x") != LNumber(1) ||
			out.RawGetInt(51).(*LTable).RawGetString("z") != LNumber(7) ||
			out.RawGetInt(101).(*LTable).RawGetString("z") != LNumber(8) ||
			out.RawGetInt(151).(*LTable).RawGetString("x") != LNumber(99) {
			t.Fatalf("unexpected values from deduplicated RecordLayouts")
		}
	}
}

func TestShapeGobAndConcurrency(t *testing.T) {
	gob.Register(LNumber(0))
	gob.Register(LString(""))
	gob.Register(LBool(false))

	// 1. Gob round-trip of FunctionProto containing both Path A (const) and Path B (batch) OP_NEWRECORD
	// across parent and child protos.
	src := `
		local function makeVec(x, y)
			return { x = x, y = y, z = 0 }
		end
		local c = { x = 1, y = 2, z = 3 }
		local d = makeVec(4, 5)
		local s = 0
		for i = 1, 100 do
			c.x = c.x + 1
			d.x = d.x + 1
			s = s + c.x + d.x + c.y + d.y + c.z + d.z
		end
		return s, c, d
	`
	L0 := NewState()
	fn0, err := L0.LoadString(src)
	if err != nil {
		L0.Close()
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(fn0.Proto); err != nil {
		L0.Close()
		t.Fatalf("gob encode failed: %v", err)
	}
	var decoded FunctionProto
	if err := gob.NewDecoder(&buf).Decode(&decoded); err != nil {
		L0.Close()
		t.Fatalf("gob decode failed: %v", err)
	}
	L0.Close()

	// Run decoded FunctionProto concurrently across 12 goroutines with -race.
	// Also share a read-only Shape table AND a Shape-backed metatable across all 12 goroutines.
	sharedL := NewState()
	defer sharedL.Close()
	if err := sharedL.DoString(`
		local fb = { fallback = 42 }
		sharedMT = { __index = fb }
		sharedRec = setmetatable({ a = 10, b = 20, c = 30 }, sharedMT)
	`); err != nil {
		t.Fatal(err)
	}
	sharedMT := sharedL.GetGlobal("sharedMT").(*LTable)
	sharedRec := sharedL.GetGlobal("sharedRec").(*LTable)
	if sharedMT.record == nil || sharedRec.record == nil {
		t.Fatalf("expected both sharedMT and sharedRec to be Shape-backed")
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			L := NewState()
			defer L.Close()
			L.SetGlobal("sharedRec", sharedRec)

			fn := L.NewFunctionFromProto(&decoded)
			L.Push(fn)
			if err := L.PCall(0, 3, nil); err != nil {
				errCh <- err
				return
			}
			sum := L.ToNumber(-3)
			cTbl := L.Get(-2).(*LTable)
			dTbl := L.Get(-1).(*LTable)
			L.Pop(3)
			if sum == 0 || cTbl.record == nil || dTbl.record == nil {
				errCh <- fmt.Errorf("unexpected decoded result: sum=%v cRec=%v dRec=%v", sum, cTbl.record, dTbl.record)
				return
			}
			if cTbl.record.shapeID != dTbl.record.shapeID {
				errCh <- fmt.Errorf("decoded parent/child protos failed to share shapeID: %d vs %d",
					cTbl.record.shapeID, dTbl.record.shapeID)
				return
			}
			if err := L.DoString(`
				local s = 0
				for i = 1, 200 do
					s = s + sharedRec.a + sharedRec.b + sharedRec.c + sharedRec.fallback
				end
				assert(s == 200 * 102)
			`); err != nil {
				errCh <- err
				return
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// 2. Stress test: 100 rounds of concurrent Gob decoding with 16 identical-layout child protos
	// across 12 goroutines, plus sequential child-first initialization, must NEVER split shapeIDs.
	var multiSrc strings.Builder
	for i := 0; i < 16; i++ {
		fmt.Fprintf(&multiSrc, "local function f%d(v) return { x = v, y = 2, z = 3 } end\n", i)
	}
	multiSrc.WriteString("return { x = 1, y = 2, z = 3 }, f0(1), f15(2)\n")

	Lsrc := NewState()
	fnMulti, err := Lsrc.LoadString(multiSrc.String())
	if err != nil {
		Lsrc.Close()
		t.Fatal(err)
	}
	var multiBuf bytes.Buffer
	if err := gob.NewEncoder(&multiBuf).Encode(fnMulti.Proto); err != nil {
		Lsrc.Close()
		t.Fatal(err)
	}
	rawGob := multiBuf.Bytes()
	Lsrc.Close()

	// 2a. Sequential child-first init must still share shapeID with parent.
	{
		var dec FunctionProto
		if err := gob.NewDecoder(bytes.NewReader(rawGob)).Decode(&dec); err != nil {
			t.Fatal(err)
		}
		L := NewState()
		_ = L.NewFunctionFromProto(dec.FunctionPrototypes[0])
		_ = L.NewFunctionFromProto(&dec)
		wantID := dec.recordSpecs[0].shape.id
		for i, ch := range dec.FunctionPrototypes {
			if ch.recordSpecs[0].shape.id != wantID {
				L.Close()
				t.Fatalf("child-first init split shapeID on child %d: got %d, want %d", i, ch.recordSpecs[0].shape.id, wantID)
			}
		}
		L.Close()
	}

	// 2b. 100 rounds x 12 concurrent goroutines initializing freshly decoded proto tree.
	for round := 0; round < 100; round++ {
		var dec FunctionProto
		if err := gob.NewDecoder(bytes.NewReader(rawGob)).Decode(&dec); err != nil {
			t.Fatal(err)
		}
		var start sync.WaitGroup
		start.Add(1)
		var rwg sync.WaitGroup
		for g := 0; g < 12; g++ {
			rwg.Add(1)
			go func() {
				defer rwg.Done()
				start.Wait()
				L := NewState()
				defer L.Close()
				_ = L.NewFunctionFromProto(&dec)
			}()
		}
		start.Done()
		rwg.Wait()

		wantID := dec.recordSpecs[0].shape.id
		for i, ch := range dec.FunctionPrototypes {
			if ch.recordSpecs[0].shape.id != wantID {
				t.Fatalf("round %d: concurrent Gob init split shapeID on child %d: got %d, want %d",
					round, i, ch.recordSpecs[0].shape.id, wantID)
			}
		}
	}

	// 2c. Concurrent read of exported RecordLayouts[0].Keys[0] while initializing decoded proto
	// must be race-free (lazy init must never write back to exported RecordLayouts).
	for round := 0; round < 20; round++ {
		var dec FunctionProto
		if err := gob.NewDecoder(bytes.NewReader(rawGob)).Decode(&dec); err != nil {
			t.Fatal(err)
		}
		var start sync.WaitGroup
		start.Add(1)
		var rwg sync.WaitGroup
		for g := 0; g < 6; g++ {
			rwg.Add(2)
			go func() {
				defer rwg.Done()
				start.Wait()
				_ = dec.RecordLayouts[0].Keys[0]
			}()
			go func() {
				defer rwg.Done()
				start.Wait()
				L := NewState()
				defer L.Close()
				_ = L.NewFunctionFromProto(&dec)
			}()
		}
		start.Done()
		rwg.Wait()
	}

	// 2d. Verify initRecordSpecs rejects zero/invalid Mode, duplicate keys, and mismatched ConstIdxs.
	for _, tc := range []struct {
		name   string
		layout RecordLayout
	}{
		{"zeroMode", RecordLayout{Keys: []string{"x", "y"}, Mode: recModeInvalid}},
		{"unknownMode", RecordLayout{Keys: []string{"x"}, Mode: RecordMode(99)}},
		{"duplicateKey", RecordLayout{Keys: []string{"x", "x"}, Mode: recModeEmpty}},
		{"unexpectedConstIdxs", RecordLayout{Keys: []string{"x"}, ConstIdxs: []int{recConstNil}, Mode: recModeEmpty}},
		{"missingConstIdxs", RecordLayout{Keys: []string{"x"}, Mode: recModeConst}},
	} {
		fp := newFunctionProto("invalid")
		fp.RecordLayouts = []RecordLayout{tc.layout}
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			fp.initRecordSpecs(nil)
		}()
		if !panicked {
			t.Fatalf("expected initRecordSpecs to reject %s", tc.name)
		}
	}
}

func TestShape2WayICToggle(t *testing.T) {
	L := NewState()
	defer L.Close()

	// Access pattern A, B, C, B, C, B, C... must evict stale A and converge on {B, C} in 2-way IC.
	fn, err := L.LoadString(`
		local function getX(o) return o.x end
		local a = { x = 1, a = 1 }
		local b = { b = 1, x = 2 }
		local c = { c1 = 1, c2 = 2, x = 3 }
		assert(getX(a) == 1)
		assert(getX(b) == 2)
		assert(getX(c) == 3)
		for i = 1, 20 do
			if getX(b) ~= 2 or getX(c) ~= 3 then error("bad") end
		end
		return b, c
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn)
	if err := L.PCall(0, 2, nil); err != nil {
		t.Fatal(err)
	}
	idB := L.Get(-2).(*LTable).record.shapeID
	idC := L.Get(-1).(*LTable).record.shapeID
	L.Pop(2)
	foundPair := false
	for i := range L.ic {
		ic := &L.ic[i]
		if (ic.data&icFlagShape) != 0 &&
			((ic.a == idB && ic.b == idC) || (ic.a == idC && ic.b == idB)) {
			foundPair = true
			break
		}
	}
	if !foundPair {
		t.Fatalf("expected 2-way Shape IC to converge on {sB, sC} after stale sA eviction")
	}
}

func TestShapeTempSlotGCAcrossYield(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Direct unit check: opNewRecordV (recModeBatch) must immediately clear temporary slots
	// R(A+1..A+depth) to valNil before any subsequent bytecode executes.
	{
		fn, err := L.LoadString(`
			local a, b, c = "s1", "s2", "s3"
			return { a = a, b = b, c = c }
		`)
		if err != nil {
			t.Fatal(err)
		}
		if len(fn.Proto.recordSpecs) != 1 || fn.Proto.recordSpecs[0].mode != recModeBatch {
			t.Fatalf("expected single recModeBatch spec, got %+v", fn.Proto.recordSpecs)
		}
		regArr := make([]tvalue, 8)
		for i := range regArr {
			regArr[i] = valNil
		}
		regArr[1] = valString("s1")
		regArr[2] = valString("s2")
		regArr[3] = valString("s3")
		opNewRecordV(L, fn.Proto, regArr, 0, 0, 0)
		if !regArr[0].isTable() || regArr[0].table().record == nil {
			t.Fatalf("expected Shape table in R(0)")
		}
		for i := 1; i <= 3; i++ {
			if !regArr[i].isNil() || regArr[i].ptr != nil {
				t.Fatalf("opNewRecordV left non-nil reference in temp slot R(%d): %+v", i, regArr[i])
			}
		}
	}

	// 2. End-to-end coroutine yield GC check.
	var freed atomic.Int32
	L.SetGlobal("makeSentinel", L.NewFunction(func(L *LState) int {
		type payload struct{ buf [64]byte }
		p := &payload{}
		runtime.SetFinalizer(p, func(*payload) {
			freed.Add(1)
		})
		ud := L.NewUserData()
		ud.Value = p
		L.Push(ud)
		return 1
	}))

	co, _ := L.NewThread()
	fn, err := co.LoadString(`
		local u1 = makeSentinel()
		local u2 = makeSentinel()
		local u3 = makeSentinel()
		local t = { a = u1, b = u2, c = u3 }
		u1, u2, u3 = nil, nil, nil
		t.a, t.b, t.c = nil, nil, nil
		coroutine.yield(1)
		return t
	`)
	if err != nil {
		t.Fatal(err)
	}
	st, err, _ := L.Resume(co, fn)
	if err != nil || st != ResumeYield {
		t.Fatalf("expected yield, got st=%v err=%v", st, err)
	}

	for i := 0; i < 20 && freed.Load() < 3; i++ {
		runtime.GC()
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
	if freed.Load() < 3 {
		t.Fatalf("OP_NEWRECORD temporary register slots pinned objects across yield: freed=%d/3", freed.Load())
	}
	runtime.KeepAlive(co)
}
