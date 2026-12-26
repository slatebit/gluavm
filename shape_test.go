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

	"github.com/slatebit/gluavm/ast"
)

func init() {
	gob.Register(LNumber(0))
	gob.Register(LString(""))
	gob.Register(LBool(false))
}

func TestShapeStructSizes(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		if got := unsafe.Sizeof(LTable{}); got != 112 {
			t.Fatalf("LTable size = %d, want 112", got)
		}
		if got := unsafe.Sizeof(fieldIC{}); got != 32 {
			t.Fatalf("fieldIC size = %d, want 32", got)
		}
		if got := unsafe.Sizeof(dynShapeNode{}); got != 32 {
			t.Fatalf("dynShapeNode size = %d, want 32", got)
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
		-- Dynamically extending a Shape metatable keeps it Shape-backed and preserves nomm.
		shapeMT.extra = 1
		assert(shapeMT.extra == 1)
		shapeMT.__index = { fallback = 350 }
		assert(shapeO1.fallback == 350)
		-- Now force degradation to Dictionary via a non-string key and re-verify.
		shapeMT[false] = true
		shapeMT.__index = { fallback = 400 }
		assert(shapeO1.fallback == 400)
		shapeMT.__index = nil
		assert(shapeO1.fallback == nil)
	`); err != nil {
		t.Fatal(err)
	}
	if shapeMT.record != nil {
		t.Fatalf("expected shapeMT to degrade to Dictionary after adding non-string key")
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
		dictCoexist = { [false] = true }
		dictCoexist.x = 200
		for i = 1, 10 do
			assert(getX(sA) == 30)
			assert(getX(sB) == 70)
			assert(getX(sC) == 100)
			assert(getX(dictCoexist) == 200)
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
	dictTbl := L.GetGlobal("dictCoexist").(*LTable)
	if dictTbl.record != nil {
		t.Fatalf("expected dictCoexist to remain Dictionary-backed")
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

func TestShapePhase2MustBeNilAndOwnNilIC(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. MustBeNil hit -> subsequent dynamic add invalidates via new shapeID.
	if err := L.DoString(`
		local function getZ(o) return o.z end
		local a = { x = 1, y = 2 }
		for i = 1, 5 do
			assert(getZ(a) == nil)
		end
		a.z = 99
		assert(getZ(a) == 99)

		-- Own optional nil slot caches real slot (not 63) and sees subsequent write immediately.
		local function getTarget(o) return o.target end
		optTbl = { x = 1, target = nil }
		for i = 1, 5 do
			assert(getTarget(optTbl) == nil)
		end
		optTbl.target = 42
		assert(getTarget(optTbl) == 42)
		optTbl.target = nil
		assert(getTarget(optTbl) == nil)
		optTbl.target = "boss"
		assert(getTarget(optTbl) == "boss")
	`); err != nil {
		t.Fatal(err)
	}

	// 2. Verify own nil slot cached real slot 1 (NOT icSlotMissing = 63), while absent key cached 63.
	{
		fn, err := L.LoadString(`
			local t = { x = 1, target = nil }
			local function readOpt(o) return o.target end
			local function readMiss(o) return o.missing end
			for i = 1, 3 do
				assert(readOpt(t) == nil)
				assert(readMiss(t) == nil)
			end
			return t, readOpt, readMiss
		`)
		if err != nil {
			t.Fatal(err)
		}
		L.Push(fn)
		if err := L.PCall(0, 3, nil); err != nil {
			t.Fatal(err)
		}
		readMissFn := L.Get(-1).(*LFunction)
		readOptFn := L.Get(-2).(*LFunction)
		tbl := L.Get(-3).(*LTable)
		L.Pop(3)
		sid := tbl.record.shapeID
		foundOpt := false
		foundMiss := false
		for i := range L.ic {
			ic := &L.ic[i]
			if (ic.data & icFlagShape) == 0 {
				continue
			}
			if ic.protoID == readOptFn.Proto.icID && ic.a == sid {
				slot := ic.data & icSlotMask
				if slot == icSlotMissing {
					t.Fatalf("own nil slot must cache real slot 1, not icSlotMissing (63)")
				}
				if slot == 1 {
					foundOpt = true
				}
			}
			if ic.protoID == readMissFn.Proto.icID && ic.a == sid {
				if (ic.data & icSlotMask) == icSlotMissing {
					foundMiss = true
				}
			}
		}
		if !foundOpt || !foundMiss {
			t.Fatalf("expected own-nil IC (%v) and MustBeNil IC (%v) to be installed", foundOpt, foundMiss)
		}
	}

	// 3. Reentrancy: __index mutates obj in-place via M1 -> MustBeNil must bind to pre-call shapeID only.
	if err := L.DoString(`
		local t = setmetatable({ a = 1 }, {
			__index = function(obj, k)
				obj.x = 42
				return 7
			end
		})
		local function getX(o) return o.x end
		assert(getX(t) == 7)
		assert(getX(t) == 42)
		assert(getX(t) == 42)
	`); err != nil {
		t.Fatal(err)
	}

	// 4. 2-way coexistence (positive slot + MustBeNil) & OP_SELF OOP metatable dispatch + hot swap.
	if err := L.DoString(`
		local function getX(o) return o.x end
		local pos = { x = 10, y = 20 }
		local neg = { a = 1, b = 2 }
		for i = 1, 10 do
			assert(getX(pos) == 10)
			assert(getX(neg) == nil)
		end

		local mt = {}
		mt.__index = mt
		function mt:calc(d) return self.x + d end
		local s1 = setmetatable({ x = 5 }, mt)
		local s2 = setmetatable({ a = 0, x = 9 }, mt)
		local function callCalc(o, d) return o:calc(d) end
		for i = 1, 10 do
			assert(callCalc(s1, 3) == 8)
			assert(callCalc(s2, 3) == 12)
		end
		-- Hot-swap prototype method after MustBeNil IC warmup.
		function mt:calc(d) return self.x * d end
		assert(callCalc(s1, 3) == 15)
		assert(callCalc(s2, 3) == 27)
		-- Hot-swap __index itself.
		mt.__index = { calc = function(self, d) return self.x - d end }
		assert(callCalc(s1, 3) == 2)
	`); err != nil {
		t.Fatal(err)
	}

	// 5. OP_GETGLOBAL on Shape env with MustBeNil and own-nil slot.
	if err := L.DoString(`
		local env = { a = 10, opt = nil }
		local function f()
			local s = 0
			for i = 1, 5 do
				s = s + a + (opt or 0) + (absent or 0)
			end
			return s
		end
		setfenv(f, env)
		assert(f() == 50)
		env.opt = 2
		assert(f() == 60)
		setmetatable(env, { __index = { absent = 3 } })
		assert(f() == 75)
	`); err != nil {
		t.Fatal(err)
	}

	// 6. Typed-nil *LTable metatable defense (both SetMetatable and direct field assignment).
	{
		var nilMT *LTable
		tb := L.NewTable()
		L.SetMetatable(tb, nilMT)
		if tb.Metatable != LNil {
			t.Fatalf("expected SetMetatable with typed-nil *LTable to normalize to LNil")
		}
		if err := L.DoString(`typedNilObj = { x = 11 }`); err != nil {
			t.Fatal(err)
		}
		obj := L.GetGlobal("typedNilObj").(*LTable)
		obj.Metatable = nilMT // direct exported field mutation with typed-nil
		if got := L.GetMetatable(obj); got != LNil {
			t.Fatalf("expected GetMetatable on typed-nil Metatable to return LNil, got %#v", got)
		}
		ud := L.NewUserData()
		ud.Metatable = nilMT
		if got := L.GetMetatable(ud); got != LNil {
			t.Fatalf("expected GetMetatable on typed-nil userdata Metatable to return LNil, got %#v", got)
		}
		if err := L.DoString(`
			assert(typedNilObj.x == 11)
			assert(typedNilObj.y == nil)
			assert(typedNilObj.y == nil)
			assert(#typedNilObj == 0)
			assert(getmetatable(typedNilObj) == nil)
			setmetatable(typedNilObj, { __index = { extra = 77 } })
			assert(typedNilObj.extra == 77)
			setmetatable(typedNilObj, nil)
			assert(typedNilObj.extra == nil)
			typedNilObj.z = 22
			assert(typedNilObj.z == 22)
		`); err != nil {
			t.Fatal(err)
		}
		// Re-assign typed-nil and verify Lua setmetatable(obj, nil) and channel:send also succeed.
		obj.Metatable = nilMT
		if !isGoroutineSafe(obj) {
			t.Fatalf("expected typed-nil Metatable table to be goroutine-safe for channel:send")
		}
		if err := L.DoString(`
			local c = channel.make(1)
			c:send(typedNilObj)
			local ok, recv = c:receive()
			assert(ok and recv == typedNilObj)
			setmetatable(typedNilObj, nil)
		`); err != nil {
			t.Fatalf("channel:send or setmetatable after typed-nil failed: %v", err)
		}
	}

	// 7. Unknown opcode raises catchable Lua error instead of silently executing NOP.
	{
		fp := newFunctionProto("badop")
		fp.Code = []uint32{opCreateABC(63, 0, 0, 0), opCreateABC(OP_RETURN, 0, 1, 0)}
		fp.DbgSourcePositions = []int{1, 1}
		fp.NumUsedRegisters = 2
		fn := L.NewFunctionFromProto(fp)
		L.Push(fn)
		err := L.PCall(0, 0, nil)
		if err == nil || !strings.Contains(err.Error(), "invalid opcode") {
			t.Fatalf("expected invalid opcode error, got %v", err)
		}
	}
}

func TestShapePhase2PartialConstAndInitRecord(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Dedup isolation between distinct partial constant templates sharing same keys.
	if err := L.DoString(`
		local v = 10
		local a = { tag = 1, flag = true, x = v + 1 }
		local b = { tag = 2, flag = false, x = v + 1 }
		assert(a.tag == 1 and a.flag == true and a.x == 11)
		assert(b.tag == 2 and b.flag == false and b.x == 11)

		-- Self-referential local assignment with partial const prefix.
		local selfv = 42
		selfv = { tag = 9, x = selfv, y = selfv + 1 }
		assert(selfv.tag == 9 and selfv.x == 42 and selfv.y == 43)
	`); err != nil {
		t.Fatal(err)
	}

	// 2. debug.getlocal reentrancy order + post-reentrant explicit nil overwrite.
	if err := L.DoString(`
		local seenA, seenB, seenC
		local function observe()
			for idx = 1, 12 do
				local _, v = debug.getlocal(2, idx)
				if type(v) == "table" and v.a == 1 then
					seenA = v.a
					seenB = v.b
					seenC = v.c
					v.b = 999
					v.c = 888
					break
				end
			end
			return 20
		end
		local t = { a = 1, b = observe(), c = 3 }
		assert(seenA == 1 and seenB == nil and seenC == nil)
		assert(t.a == 1 and t.b == 20 and t.c == 3)

		-- Explicit b = nil after reentrant expression must still clear callback mutation.
		local function writeB()
			for idx = 1, 12 do
				local _, v = debug.getlocal(2, idx)
				if type(v) == "table" then
					v.b = 777
					break
				end
			end
			return 5
		end
		local t2 = { a = writeB(), b = nil }
		assert(t2.a == 5 and t2.b == nil)
	`); err != nil {
		t.Fatal(err)
	}

	// 3. Callbacks during OP_INITRECORD: debug.setlocal swap, __newindex, dynamic transition, Dictionary, yield, error.
	if err := L.DoString(`
		local swapped = { alt = 1 }
		local function swapTarget()
			for idx = 1, 12 do
				local _, v = debug.getlocal(2, idx)
				if type(v) == "table" and v.k == 1 then
					debug.setlocal(2, idx, swapped)
					break
				end
			end
			return 55
		end
		local out = { k = 1, y = swapTarget(), z = 66 }
		assert(out == swapped and swapped.y == 55 and swapped.z == 66 and swapped.alt == 1)

		local niCalls = 0
		local function attachNI()
			for idx = 1, 12 do
				local _, v = debug.getlocal(2, idx)
				if type(v) == "table" and v.k == 2 then
					setmetatable(v, {
						__newindex = function(obj, key, val)
							niCalls = niCalls + 1
							rawset(obj, key, val * 10)
						end
					})
					break
				end
			end
			return 3
		end
		local tNI = { k = 2, a = attachNI(), b = 4 }
		assert(niCalls == 2 and tNI.a == 30 and tNI.b == 40)

		local function forceDict()
			for idx = 1, 12 do
				local _, v = debug.getlocal(2, idx)
				if type(v) == "table" and v.k == 3 then
					v[false] = true
					break
				end
			end
			return 9
		end
		local tD = { k = 3, a = forceDict(), b = 10 }
		assert(tD.k == 3 and tD.a == 9 and tD.b == 10 and tD[false] == true)

		local co = coroutine.create(function(n)
			return { tag = "co", a = coroutine.yield(n), b = n + 1 }
		end)
		local ok1, y1 = coroutine.resume(co, 7)
		assert(ok1 and y1 == 7)
		local ok2, res = coroutine.resume(co, 70)
		assert(ok2 and res.tag == "co" and res.a == 70 and res.b == 8)

		local okErr = pcall(function()
			return { tag = "err", a = error("boom"), b = 1 }
		end)
		assert(not okErr)
	`); err != nil {
		t.Fatal(err)
	}

	// 4. High constant pool (>256) fallback preserves prefilled constants AND exact
	// HEAD constant-pool ordering at the 249..256 RK boundary (P1-1 Counterexamples A & B).
	{
		var sb strings.Builder
		sb.WriteString("local acc = 0\n")
		for i := 0; i < 270; i++ {
			fmt.Fprintf(&sb, "acc = acc + %d\n", i+1000)
		}
		sb.WriteString(`
			local function obs() return 7 end
			local t = { tag = 42, highKey = obs(), b = true, c = nil }
			assert(t.tag == 42 and t.highKey == 7 and t.b == true and t.c == nil)
			return t
		`)
		if err := L.DoString(sb.String()); err != nil {
			t.Fatal(err)
		}

		// Counterexample A: 249 constants before { tag = 42, a = f(101..104), key = observe() }.
		// Constant pool order must keep "key" at index 256 so temp key register behavior matches HEAD.
		var sbA strings.Builder
		sbA.WriteString(`
			local function f(...) return 1 end
			local seenKey
			local function observe()
				local _, k = debug.getlocal(2, 3)
				seenKey = k
				if k == "key" then
					debug.setlocal(2, 3, "alt")
				end
				return 7
			end
			local function build()
				local s = 0
		`)
		for i := 1; i <= 249; i++ {
			fmt.Fprintf(&sbA, "s = s + %d\n", i+10000)
		}
		sbA.WriteString(`
				return { tag = 42, a = f(101, 102, 103, 104), key = observe() }
			end
			local q = build()
			assert(seenKey == "key", "expected observe to see temp key 'key', got " .. tostring(seenKey))
			assert(q.tag == 42 and q.a == 1 and q.key == nil and q.alt == 7)
		`)
		if err := L.DoString(sbA.String()); err != nil {
			t.Fatalf("P1-1 Counterexample A failed: %v", err)
		}

		// Counterexample B: 1 live local v + 247 distinct number constants (0 and 20001..20246)
		// + "a".."h" (total 255 constants 0..254, so "z" lands at exact RK boundary 255)
		// + 252 returned v + 9-field non-reentrant constructor (HEAD uses exactly 255 regs).
		// Prefilled constants a..h must NOT push z past constant index 255 and cause register overflow.
		var sbB strings.Builder
		sbB.WriteString("local function build()\nlocal v = true\ndo\nlocal s = 0\n")
		for i := 1; i <= 246; i++ {
			fmt.Fprintf(&sbB, "s = s + %d\n", i+20000)
		}
		sbB.WriteString(`local _k = "a" .. "b" .. "c" .. "d" .. "e" .. "f" .. "g" .. "h"` + "\nend\n")
		sbB.WriteString("return ")
		for i := 0; i < 252; i++ {
			sbB.WriteString("v, ")
		}
		sbB.WriteString("{ z = not v, a = 1, b = 2, c = 3, d = 4, e = 5, f = 6, g = 7, h = 8 }\nend\n")
		sbB.WriteString("local res = { build() }\nlocal t = res[253]\nassert(t.z == false and t.a == 1 and t.h == 8)\n")
		if err := L.DoString(sbB.String()); err != nil {
			t.Fatalf("P1-1 Counterexample B failed: %v", err)
		}
	}

	// 5. >512 RecordInits in one function (using <=20 unique key constants so RK keys stay <=255)
	// plus nested constructors competing for the final descriptor slots.
	{
		var sb strings.Builder
		sb.WriteString("local sum = 0\nlocal x = 1\n")
		// Generate 160 distinct 4-field layouts from 16 key names (16 constants << 255)
		// -> >512 unique (LayoutIdx, Slot) pairs to saturate RecordInits at 512 and fall back cleanly.
		keys := make([]string, 16)
		for i := range keys {
			keys[i] = fmt.Sprintf("k%d", i)
		}
		count := 0
		for a := 0; a < 16 && count < 200; a++ {
			for b := a + 1; b < 16 && count < 200; b++ {
				for c := b + 1; c < 16 && count < 200; c++ {
					for d := c + 1; d < 16 && count < 200; d++ {
						fmt.Fprintf(&sb, "do local t = { %s = 10, %s = x + 1, %s = { %s = x + 2, %s = x + 3 }, %s = x + 4 }; sum = sum + t.%s + t.%s + t.%s.%s + t.%s.%s + t.%s end\n",
							keys[a], keys[b], keys[c], keys[a], keys[d], keys[d],
							keys[a], keys[b], keys[c], keys[a], keys[c], keys[d], keys[d])
						count++
					}
				}
			}
		}
		fmt.Fprintf(&sb, "assert(sum == %d * (10 + 2 + 3 + 4 + 5))\n", count)
		fn, err := L.LoadString(sb.String())
		if err != nil {
			t.Fatal(err)
		}
		if len(fn.Proto.RecordInits) != 512 {
			t.Fatalf("expected RecordInits to saturate at 512, got %d", len(fn.Proto.RecordInits))
		}
		L.Push(fn)
		if err := L.PCall(0, 0, nil); err != nil {
			t.Fatal(err)
		}

		// 5b. Cross-template RecordInit dedup: 400 partial-const rows with identical keys
		// but distinct id constants share only 2 RecordInits (not 512) and survive gob round-trip.
		var sbDedup strings.Builder
		sbDedup.WriteString("local v = 3\nlocal rows = {\n")
		for i := 1; i <= 400; i++ {
			fmt.Fprintf(&sbDedup, "{ id = %d, x = v + 1, y = v + 2 },\n", i)
		}
		sbDedup.WriteString("}\nlocal sum = 0\nfor i = 1, #rows do sum = sum + rows[i].id + rows[i].x + rows[i].y end\nreturn sum\n")
		fnDedup, err := L.LoadString(sbDedup.String())
		if err != nil {
			t.Fatal(err)
		}
		if len(fnDedup.Proto.RecordInits) != 2 {
			t.Fatalf("expected 400 same-shape partial-const rows to share 2 RecordInits, got %d", len(fnDedup.Proto.RecordInits))
		}
		var dedupBuf bytes.Buffer
		if err := gob.NewEncoder(&dedupBuf).Encode(fnDedup.Proto); err != nil {
			t.Fatal(err)
		}
		var dedupDecoded FunctionProto
		if err := gob.NewDecoder(bytes.NewReader(dedupBuf.Bytes())).Decode(&dedupDecoded); err != nil {
			t.Fatal(err)
		}
		fnDedup2 := L.NewFunctionFromProto(&dedupDecoded)
		L.Push(fnDedup2)
		if err := L.PCall(0, 1, nil); err != nil {
			t.Fatal(err)
		}
		wantSum := LNumber(400*401/2 + 400*(4+5))
		if got := L.Get(-1); got != wantSum {
			t.Fatalf("cross-template dedup gob sum = %v, want %v", got, wantSum)
		}
		L.Pop(1)

		// 5c. Nested constructor layout reservation at opMaxArgBx (last RecordLayout slot):
		// outer B2 reserves the final slot so inner falls back to OP_NEWTABLE without compile error.
		{
			fc := newFuncContext("layout_cap", nil)
			fc.Proto.RecordLayouts = make([]RecordLayout, opMaxArgBx) // 1 slot left (index opMaxArgBx)
			exOuter := &ast.TableExpr{
				Fields: []*ast.Field{
					{
						Key: &ast.StringExpr{Value: "outer"},
						Value: &ast.TableExpr{
							Fields: []*ast.Field{
								{Key: &ast.StringExpr{Value: "inside"}, Value: &ast.TrueExpr{}},
							},
						},
					},
				},
			}
			if !tryCompileRecordTableExpr(fc, 0, exOuter, ecnone(0)) {
				t.Fatalf("expected outer B2 to compile using the last RecordLayout slot")
			}
			if len(fc.Proto.RecordLayouts) != opMaxArgBx+1 {
				t.Fatalf("expected RecordLayouts len=%d, got %d", opMaxArgBx+1, len(fc.Proto.RecordLayouts))
			}
			if fc.reservedLayouts != 0 {
				t.Fatalf("expected reservedLayouts to return to 0, got %d", fc.reservedLayouts)
			}
		}
	}

	// 6. Short-lived coroutines executing B2 OP_INITRECORD, single missing/nil reads,
	// or single dynamic transitions do NOT allocate private 8 KiB L.ic.
	{
		cases := []struct {
			name string
			src  string
		}{
			{"B2_PartialConst", `local v = 10; return { tag = "ok", x = v, y = v + 1, z = v + 2 }`},
			{"SingleMissingRead", `local o = { x = 1 }; return o.missing`},
			{"SingleOwnNilRead", `local o = { x = nil }; return o.x`},
			{"SingleEmptyPromote", `local o = {}; o.x = 1; return o`},
			{"SinglePostConstructAdd", `local o = { x = 1, y = 2 }; o.z = 3; return o`},
		}
		for _, tc := range cases {
			fn, err := L.LoadString(tc.src)
			if err != nil {
				t.Fatalf("%s compile: %v", tc.name, err)
			}
			co, _ := L.NewThread()
			co.Push(fn)
			if err := co.PCall(0, 1, nil); err != nil {
				t.Fatalf("%s exec: %v", tc.name, err)
			}
			if co.ic != &emptyFieldIC {
				t.Fatalf("%s: expected short-lived coroutine to keep sharing emptyFieldIC", tc.name)
			}
		}
	}

	// 7. Gob round-trip + corrupt payload validation + concurrent read under -race.
	{
		fn, err := L.LoadString(`
			local v = ...
			return { tag = "gob", x = v, y = v + 1 }
		`)
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(fn.Proto); err != nil {
			t.Fatal(err)
		}
		var decoded FunctionProto
		if err := gob.NewDecoder(bytes.NewReader(buf.Bytes())).Decode(&decoded); err != nil {
			t.Fatal(err)
		}
		// Concurrent read of exported RecordInits while NewFunctionFromProto initializes caches.
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if len(decoded.RecordInits) > 0 {
					_ = decoded.RecordInits[0].Slot
				}
			}
		}()
		go func() {
			defer wg.Done()
			L2 := NewState()
			defer L2.Close()
			f2 := L2.NewFunctionFromProto(&decoded)
			L2.Push(f2)
			L2.Push(LNumber(5))
			if err := L2.PCall(1, 1, nil); err != nil {
				t.Errorf("gob exec failed: %v", err)
				return
			}
			tb := L2.Get(-1).(*LTable)
			if tb.RawGetString("tag") != LString("gob") || tb.RawGetString("y") != LNumber(6) {
				t.Errorf("unexpected gob table values")
			}
		}()
		wg.Wait()

		// Corrupt gob: OP_INITRECORD present in Code when RecordInits is empty (must panic!).
		expectPanic := func(name string, mutate func(fp *FunctionProto)) {
			t.Helper()
			var bad FunctionProto
			if err := gob.NewDecoder(bytes.NewReader(buf.Bytes())).Decode(&bad); err != nil {
				t.Fatal(err)
			}
			mutate(&bad)
			panicked := false
			func() {
				defer func() {
					if recover() != nil {
						panicked = true
					}
				}()
				L.NewFunctionFromProto(&bad)
			}()
			if !panicked {
				t.Fatalf("expected panic for corrupt gob case: %s", name)
			}
		}
		expectPanic("empty RecordInits with OP_INITRECORD in Code", func(fp *FunctionProto) {
			fp.RecordInits = nil
		})
		expectPanic("recConstDynamic in recModeConst", func(fp *FunctionProto) {
			fp.RecordLayouts[0].Mode = recModeConst
			fp.RecordInits = nil
			fp.Code = []uint32{opCreateABC(OP_RETURN, 0, 1, 0)}
		})
		expectPanic("RecordInit targeting prefilled constant slot", func(fp *FunctionProto) {
			fp.RecordInits[0].Slot = 0
		})
		expectPanic("RecordInit key mismatch", func(fp *FunctionProto) {
			fp.RecordInits[0].KeyIdx = 0
		})
	}
}

func TestShapePhase2DynamicTransitions(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Empty {} chained growth 1 -> 4 -> 5 -> 8 -> 9 -> 16 -> 17 -> 32 -> 33 (degrade).
	{
		var sb strings.Builder
		sb.WriteString("dynChain = {}\n")
		for i := 1; i <= 32; i++ {
			fmt.Fprintf(&sb, "dynChain.f%d = %d\n", i, i)
		}
		if err := L.DoString(sb.String()); err != nil {
			t.Fatal(err)
		}
		tb := L.GetGlobal("dynChain").(*LTable)
		if tb.record == nil || tb.record.shape.depth != 32 || tb.hashCount != 32 {
			t.Fatalf("expected 32-field dynamic Shape table, got rec=%v hashCount=%d", tb.record, tb.hashCount)
		}
		for i := 1; i <= 32; i++ {
			if got := tb.RawGetString(fmt.Sprintf("f%d", i)); got != LNumber(i) {
				t.Fatalf("f%d = %v, want %d", i, got, i)
			}
		}
		if err := L.DoString("dynChain.f33 = 33"); err != nil {
			t.Fatal(err)
		}
		if tb.record != nil || (tb.flags&tableFlagEverDict) == 0 || tb.RawGetString("f33") != LNumber(33) {
			t.Fatalf("expected 33rd field to degrade cleanly to Dictionary")
		}
	}

	// 2. Static {x,y} post-construct add z (0-alloc in-place extend) & 4->8 cross-tier commit (everLive + nomm).
	if err := L.DoString(`
		inPlaceTbl = { x = 1, y = 2 }
	`); err != nil {
		t.Fatal(err)
	}
	inPlaceTbl := L.GetGlobal("inPlaceTbl").(*LTable)
	origRec := inPlaceTbl.record
	if origRec == nil {
		t.Fatal("expected static Shape table")
	}
	if err := L.DoString(`
		inPlaceTbl.z = 3
		assert(inPlaceTbl.x == 1 and inPlaceTbl.y == 2 and inPlaceTbl.z == 3)
	`); err != nil {
		t.Fatal(err)
	}
	if inPlaceTbl.record != origRec {
		t.Fatalf("expected 2->3 transition to extend shapeStorage4 in-place with zero allocation")
	}
	if err := L.DoString(`
		-- Cross-tier 4->8 tombstone everLive check:
		local t = { a = 1, b = 2, c = 3, d = 4 }
		t.e = 5
		t.e = nil
		t.f = 6
		local k, v = next(t, "e")
		assert(k == "f" and v == 6)

		-- Cross-tier 4->8 metatable nomm invalidation check:
		local mt = { a = 1, b = 2, c = 3, d = 4 }
		local o = setmetatable({}, mt)
		assert(o.x == nil)
		mt.__index = { x = 42 }
		assert(o.x == 42)
	`); err != nil {
		t.Fatal(err)
	}

	// 3. __newindex 7-state matrix (including absent key + nil write still invoking __newindex).
	if err := L.DoString(`
		local log = {}
		local mt = {
			__newindex = function(obj, k, v)
				log[#log + 1] = k .. "=" .. tostring(v)
			end
		}
		niShape = setmetatable({ a = 1, b = nil }, mt)
		niEmpty = setmetatable({}, mt)
		niShape.a = 10      -- live own key -> no __newindex
		niShape.b = 20      -- own nil slot -> __newindex
		niShape.c = 30      -- absent key non-nil -> __newindex, NO transition
		niShape.d = nil     -- absent key nil -> MUST still invoke __newindex
		niEmpty.x = 1       -- empty table -> __newindex, NO promotion
		niEmpty.y = nil     -- empty table nil -> MUST still invoke __newindex
		assert(niShape.a == 10 and niShape.b == nil and niShape.c == nil)
		assert(#log == 5)
		assert(log[1] == "b=20" and log[2] == "c=30" and log[3] == "d=nil" and log[4] == "x=1" and log[5] == "y=nil")
	`); err != nil {
		t.Fatal(err)
	}
	niShape := L.GetGlobal("niShape").(*LTable)
	niEmpty := L.GetGlobal("niEmpty").(*LTable)
	if niShape.record == nil || niShape.record.shape.depth != 2 {
		t.Fatalf("expected niShape to stay unmodified at depth 2 when __newindex fired")
	}
	if niEmpty.record != nil {
		t.Fatalf("expected niEmpty not to promote when __newindex fired")
	}

	// 4. Anti-oscillation: emptied Dictionary must never re-promote to Shape (10,000 iters).
	if err := L.DoString(`
		oscTbl = {}
		for i = 1, 10000 do
			oscTbl.x = i
			oscTbl[false] = i
			oscTbl[false] = nil
			oscTbl.x = nil
		end
		oscTbl.x = 123
		assert(oscTbl.x == 123)
	`); err != nil {
		t.Fatal(err)
	}
	oscTbl := L.GetGlobal("oscTbl").(*LTable)
	if oscTbl.record != nil || (oscTbl.flags&tableFlagEverDict) == 0 {
		t.Fatalf("expected oscTbl to remain Dictionary permanently after degradation")
	}

	// 5. Static <-> Dynamic shapeID convergence within the same script on a fresh LState.
	{
		Lconv := NewState()
		defer Lconv.Close()
		if err := Lconv.DoString(`
			convStatic = { x = 1, y = 2 }
			convDyn = {}
			convDyn.x = 10
			convDyn.y = 20
		`); err != nil {
			t.Fatal(err)
		}
		convStatic := Lconv.GetGlobal("convStatic").(*LTable)
		convDyn := Lconv.GetGlobal("convDyn").(*LTable)
		if convStatic.record == nil || convDyn.record == nil || convStatic.record.shapeID != convDyn.record.shapeID {
			t.Fatalf("expected static and dynamic tables with identical key order to share shapeID: static=%v dyn=%v", convStatic.record, convDyn.record)
		}
	}

	// 6. ForEach during in-place extend (3->4) and cross-tier growth (4->5).
	for _, initScript := range []string{
		`feTbl = { a = 1, b = 2, c = 3 }`,
		`feTbl = { a = 1, b = 2, c = 3, d = 4 }`,
	} {
		if err := L.DoString(initScript); err != nil {
			t.Fatal(err)
		}
		feTbl := L.GetGlobal("feTbl").(*LTable)
		seen := map[string]LValue{}
		feTbl.ForEach(func(k, v LValue) {
			ks := k.String()
			seen[ks] = v
			if ks == "a" {
				if err := L.DoString(`feTbl.extra = 99`); err != nil {
					t.Errorf("extend inside ForEach failed: %v", err)
				}
			}
		})
		if seen["a"] != LNumber(1) || seen["b"] != LNumber(2) || seen["c"] != LNumber(3) {
			t.Fatalf("ForEach observed corrupted entries during growth: %+v", seen)
		}
		if feTbl.RawGetString("extra") != LNumber(99) {
			t.Fatalf("expected feTbl.extra == 99 after ForEach")
		}
	}

	// 7. OP_SETTABLE dynamic string keys do NOT pollute shapePool.
	{
		L2 := NewState()
		defer L2.Close()
		if err := L2.DoString(`
			local t = {}
			for i = 1, 500 do
				t["k" .. i] = i
			end
			assert(t.k500 == 500)
		`); err != nil {
			t.Fatal(err)
		}
		if L2.G.shapePool != nil {
			t.Fatalf("OP_SETTABLE dynamic key loop should not allocate or pollute shapePool")
		}
	}

	// 8. Go RawSetString("missing", LNil) does not degrade; non-nil unknown degrades without touching shapePool.
	{
		L2 := NewState()
		defer L2.Close()
		if err := L2.DoString(`rawTbl = { a = 1 }`); err != nil {
			t.Fatal(err)
		}
		rt := L2.GetGlobal("rawTbl").(*LTable)
		rt.RawSetString("missing", LNil)
		if rt.record == nil {
			t.Fatalf("RawSetString(missing, LNil) must not degrade Shape table")
		}
		rt.RawSetString("extra", LNumber(2))
		if rt.record != nil || L2.G.shapePool != nil {
			t.Fatalf("RawSetString unknown non-nil must degrade to Dictionary without touching shapePool")
		}
	}

	// 9. RepeatedLoadSameLayout (10,000 reloads) must reuse canonical source node and NOT exhaust pool.
	{
		L2 := NewState()
		defer L2.Close()
		for i := 0; i < 10000; i++ {
			fn, err := L2.LoadString(`local t = { x = 1 }; t.y = 2; return t.x + t.y`)
			if err != nil {
				t.Fatal(err)
			}
			L2.Push(fn)
			if err := L2.PCall(0, 1, nil); err != nil {
				t.Fatal(err)
			}
			if L2.Get(-1) != LNumber(3) {
				t.Fatalf("iter %d: unexpected result %v", i, L2.Get(-1))
			}
			L2.Pop(1)
		}
		if L2.G.shapePool == nil || len(L2.G.shapePool.nodes) > 4 {
			t.Fatalf("expected RepeatedLoadSameLayout to reuse canonical nodes, got len(nodes)=%d", len(L2.G.shapePool.nodes))
		}
	}

	// 10. Pool boundaries: 4094->4096 (required=2 succeeds), 4095 (required=2 fails atomically),
	// 4096 cap (existing edges still work), root fan-out 64, non-root fan-out 16, and seedProtoShapes dedup.
	{
		// 10a. 4094 -> 4096 with required=2 succeeds cleanly.
		L4094 := NewState()
		pool4094 := L4094.ensureShapePool()
		for len(pool4094.nodes) < maxDynShapes-2 {
			k := fmt.Sprintf("p_%d", len(pool4094.nodes))
			pool4094.nodes = append(pool4094.nodes, dynShapeNode{shape: buildTableShape([]string{k})})
		}
		if len(pool4094.nodes) != 4094 {
			t.Fatalf("expected 4094 nodes, got %d", len(pool4094.nodes))
		}
		src4094 := buildTableShape([]string{"src_4094"})
		idx4095, _, ok := pool4094.resolveTransition(src4094, "dst", hashString("dst"))
		if !ok || idx4095 != 4095 || len(pool4094.nodes) != 4096 {
			t.Fatalf("expected 4094->4096 required=2 transition to succeed at idx 4095, got ok=%v idx=%d len=%d", ok, idx4095, len(pool4094.nodes))
		}
		L4094.Close()

		// 10b. 4095 (required=2 fails atomically) and 4096 full cap (existing edges still work).
		L2 := NewState()
		defer L2.Close()
		pool := L2.ensureShapePool()
		toIdx0, _, ok := pool.resolveTransition(nil, "keep", hashString("keep"))
		if !ok || toIdx0 == 0 {
			t.Fatal("failed to seed initial edge")
		}
		for len(pool.nodes) < maxDynShapes-1 {
			k := fmt.Sprintf("pad_%d", len(pool.nodes))
			sh := buildTableShape([]string{k})
			pool.nodes = append(pool.nodes, dynShapeNode{shape: sh})
		}
		if len(pool.nodes) != 4095 {
			t.Fatalf("expected 4095 nodes, got %d", len(pool.nodes))
		}
		unbridged := buildTableShape([]string{"src_4095"})
		if _, _, ok := pool.resolveTransition(unbridged, "dst", hashString("dst")); ok {
			t.Fatalf("expected required=2 transition at len(nodes)=4095 to fail cleanly")
		}
		if len(pool.nodes) != 4095 {
			t.Fatalf("failed required=2 transition leaked a node: len=%d", len(pool.nodes))
		}
		lastIdx, _, ok := pool.resolveTransition(nil, "last4095", hashString("last4095"))
		if !ok || lastIdx != 4095 || len(pool.nodes) != 4096 {
			t.Fatalf("expected last node at 4095, got idx=%d ok=%v len=%d", lastIdx, ok, len(pool.nodes))
		}
		if _, _, ok := pool.resolveTransition(nil, "overflow4096", hashString("overflow4096")); ok {
			t.Fatalf("expected new node at len(nodes)=4096 to fail")
		}
		if gotIdx, _, ok := pool.resolveTransition(nil, "keep", hashString("keep")); !ok || gotIdx != toIdx0 {
			t.Fatalf("existing transition edge broke when pool hit cap: ok=%v idx=%d want=%d", ok, gotIdx, toIdx0)
		}

		// 10c. Root fan-out cap (64) and non-root fan-out cap (16) keep existing edges working.
		Lfan := NewState()
		defer Lfan.Close()
		pfan := Lfan.ensureShapePool()
		var firstRootIdx uint16
		for i := 0; i < maxRootTransitions; i++ {
			k := fmt.Sprintf("rk_%d", i)
			idx, _, ok := pfan.resolveTransition(nil, k, hashString(k))
			if !ok {
				t.Fatalf("root edge %d failed unexpectedly", i)
			}
			if i == 0 {
				firstRootIdx = idx
			}
		}
		if _, _, ok := pfan.resolveTransition(nil, "rk_overflow", hashString("rk_overflow")); ok {
			t.Fatalf("expected 65th root transition to fail")
		}
		if got, _, ok := pfan.resolveTransition(nil, "rk_0", hashString("rk_0")); !ok || got != firstRootIdx {
			t.Fatalf("existing root edge broke after overflow: ok=%v got=%d want=%d", ok, got, firstRootIdx)
		}
		nonRoot := pfan.nodes[firstRootIdx].shape
		var firstChildIdx uint16
		for i := 0; i < maxShapeTransitions; i++ {
			k := fmt.Sprintf("ck_%d", i)
			idx, _, ok := pfan.resolveTransition(nonRoot, k, hashString(k))
			if !ok {
				t.Fatalf("non-root edge %d failed unexpectedly", i)
			}
			if i == 0 {
				firstChildIdx = idx
			}
		}
		if _, _, ok := pfan.resolveTransition(nonRoot, "ck_overflow", hashString("ck_overflow")); ok {
			t.Fatalf("expected 17th non-root transition to fail")
		}
		if got, _, ok := pfan.resolveTransition(nonRoot, "ck_0", hashString("ck_0")); !ok || got != firstChildIdx {
			t.Fatalf("existing non-root edge broke after overflow: ok=%v got=%d want=%d", ok, got, firstChildIdx)
		}

		// 10d. Transition IC takes over after one-time historical overwrite (P2-3).
		Ltr := NewState()
		defer Ltr.Close()
		fnTr, err := Ltr.LoadString(`
			local function setZ(o, v)
				o.z = v
			end
			setZ({ x = 1, y = 1, z = 1 }, 1)
			for i = 1, 20 do
				local t = { x = i, y = i }
				setZ(t, i)
				assert(t.z == i)
			end
			return setZ
		`)
		if err != nil {
			t.Fatal(err)
		}
		Ltr.Push(fnTr)
		if err := Ltr.PCall(0, 1, nil); err != nil {
			t.Fatal(err)
		}
		setZFn := Ltr.Get(-1).(*LFunction)
		foundTrans := false
		for i := range Ltr.ic {
			ic := &Ltr.ic[i]
			if ic.protoID == setZFn.Proto.icID && (ic.data&icFlagTransition) != 0 {
				foundTrans = true
				break
			}
		}
		if !foundTrans {
			t.Fatalf("expected Transition IC to take over after historical overwrite + 20 transitions")
		}

		// 10e. seedProtoShapes uses a replaceable cache (still caches hot proto after 300+ loads)
		// and skips pure leaf protos without touching the cache (P2-3).
		var sbSeed strings.Builder
		sbSeed.WriteString("return {\n")
		for i := 1; i <= 2048; i++ {
			fmt.Fprintf(&sbSeed, "{ x = %d },\n", i)
		}
		sbSeed.WriteString("}\n")
		Lseed := NewState()
		defer Lseed.Close()
		fnSeed, err := Lseed.LoadString(sbSeed.String())
		if err != nil {
			t.Fatal(err)
		}
		Lseed.ensureShapePool()
		for i := 0; i < 300; i++ {
			if _, err := Lseed.LoadString("return 1"); err != nil {
				t.Fatal(err)
			}
		}
		// Pure leaf scripts must not have filled the replaceable cache.
		nonZero := 0
		for _, id := range Lseed.G.shapePool.seededProtos {
			if id != 0 {
				nonZero++
			}
		}
		if nonZero != 0 {
			t.Fatalf("expected pure leaf protos to skip seededProtos, got %d non-zero entries", nonZero)
		}
		for i := 0; i < 200; i++ {
			_ = Lseed.NewFunctionFromProto(fnSeed.Proto)
		}
		slot := fnSeed.Proto.icID & seededProtoCacheMask
		if Lseed.G.shapePool.seededProtos[slot] != fnSeed.Proto.icID {
			t.Fatalf("expected proto icID %d in seededProtos[%d], got %d", fnSeed.Proto.icID, slot, Lseed.G.shapePool.seededProtos[slot])
		}
	}

	// 11. GC collection: holding a returned dynamic Shape table does NOT keep shapePool alive once Global is unreachable.
	{
		var poolFreed atomic.Int32
		var escaped *LTable
		func() {
			L2 := NewState()
			if err := L2.DoString(`
				local t = {}
				t.x = 1
				t.y = 2
				t.z = 3
				return t
			`); err != nil {
				t.Fatal(err)
			}
			escaped = L2.Get(-1).(*LTable)
			if escaped.record == nil || L2.G.shapePool == nil {
				t.Fatalf("expected dynamic Shape table and shapePool")
			}
			runtime.SetFinalizer(L2.G.shapePool, func(*shapePool) {
				poolFreed.Add(1)
			})
			L2.Close()
		}()
		for i := 0; i < 25 && poolFreed.Load() == 0; i++ {
			runtime.GC()
			runtime.Gosched()
			time.Sleep(5 * time.Millisecond)
		}
		if escaped.RawGetString("z") != LNumber(3) {
			t.Fatalf("escaped table corrupted")
		}
		if poolFreed.Load() == 0 {
			t.Fatalf("expected shapePool to be garbage collected while escaped dynamic Shape table stays alive")
		}
		runtime.KeepAlive(escaped)
	}

	// 12. 12-goroutine -race concurrency: shared Proto static->dynamic transitions + shared read-only dynamic table.
	{
		fn, err := L.LoadString(`
			local t = { x = 1, y = 2 }
			t.z = 3
			t.w = 4
			local d = {}
			d.a = t.x + t.w
			d.b = t.y + t.z
			return d.a + d.b
		`)
		if err != nil {
			t.Fatal(err)
		}
		proto := fn.Proto

		// Build a frozen dynamic Shape table to share read-only across goroutines.
		Lsrc := NewState()
		if err := Lsrc.DoString(`
			local mt = { __index = { calc = function(self) return self.x + self.y end } }
			local t = {}
			t.x = 11
			t.y = 22
			setmetatable(t, mt)
			return t
		`); err != nil {
			t.Fatal(err)
		}
		sharedDyn := Lsrc.Get(-1).(*LTable)
		if sharedDyn.record == nil {
			t.Fatalf("expected sharedDyn to be Shape-backed")
		}

		var wg sync.WaitGroup
		for g := 0; g < 12; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				Lg := NewState()
				defer Lg.Close()
				Lg.SetGlobal("sharedDyn", sharedDyn)
				for iter := 0; iter < 50; iter++ {
					f := Lg.NewFunctionFromProto(proto)
					Lg.Push(f)
					if err := Lg.PCall(0, 1, nil); err != nil {
						t.Errorf("concurrent proto exec failed: %v", err)
						return
					}
					if Lg.Get(-1) != LNumber(10) {
						t.Errorf("unexpected sum %v", Lg.Get(-1))
						return
					}
					Lg.Pop(1)
				}
				if err := Lg.DoString(`
					for i = 1, 20 do
						assert(sharedDyn.x == 11 and sharedDyn.y == 22)
						assert(sharedDyn.absent == nil)
						assert(sharedDyn:calc() == 33)
					end
				`); err != nil {
					t.Errorf("concurrent read-only dynamic Shape failed: %v", err)
				}
			}()
		}
		wg.Wait()
		Lsrc.Close()
	}
}

func TestShapePhase2Differential(t *testing.T) {
	// Randomized differential test: execute identical generated Lua programs
	// against Shape-backed tables vs forced Dictionary tables (seeded with [false]=true)
	// across recModePartialConst, OP_INITRECORD, dynamic {} chains, static->dynamic
	// extensions, MustBeNil, own-nil slots, __index/__newindex, pairs/next, and gob round-trip.
	var rng uint64 = 0x9e3779b97f4a7c15
	nextRand := func() uint64 {
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		return rng
	}
	keys := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"}
	vals := []string{"1", "2", "0", "-0.0", "true", "false", "nil", `"s"`, "v + 1", "v * 2"}

	runScript := func(src string, useGob bool) (string, error) {
		L := NewState()
		defer L.Close()
		fn, err := L.LoadString(src)
		if err != nil {
			return "", err
		}
		if useGob {
			var buf bytes.Buffer
			if err := gob.NewEncoder(&buf).Encode(fn.Proto); err != nil {
				return "", err
			}
			var decoded FunctionProto
			if err := gob.NewDecoder(bytes.NewReader(buf.Bytes())).Decode(&decoded); err != nil {
				return "", err
			}
			fn = L.NewFunctionFromProto(&decoded)
		}
		L.Push(fn)
		if err := L.PCall(0, 1, nil); err != nil {
			return "", err
		}
		return L.Get(-1).String(), nil
	}

	const totalCases = 3000
	for tc := 0; tc < totalCases; tc++ {
		nInit := int(nextRand()%8) + 1
		nAdd := int(nextRand()%6) + 1
		useEmpty := nextRand()%3 == 0
		useMT := nextRand()%4 == 0
		useGob := nextRand()%5 == 0

		// Pick distinct key permutation.
		perm := make([]string, len(keys))
		copy(perm, keys)
		for i := len(perm) - 1; i > 0; i-- {
			j := int(nextRand() % uint64(i+1))
			perm[i], perm[j] = perm[j], perm[i]
		}

		initVals := make([]string, nInit)
		for i := 0; i < nInit; i++ {
			initVals[i] = vals[int(nextRand()%uint64(len(vals)))]
		}
		addVals := make([]string, nAdd)
		for i := 0; i < nAdd; i++ {
			addVals[i] = vals[int(nextRand()%uint64(len(vals)))]
		}
		delIdx := int(nextRand() % uint64(nInit))
		reAddVal := vals[int(nextRand()%uint64(len(vals)))]

		gen := func(forceDict bool) string {
			var sb strings.Builder
			sb.WriteString("local v = 5\nlocal ni = 0\nlocal idx = 0\n")
			if useEmpty {
				if forceDict {
					sb.WriteString("local t = { [false] = true }\nt[false] = nil\n")
				} else {
					sb.WriteString("local t = {}\n")
				}
				for i := 0; i < nInit; i++ {
					fmt.Fprintf(&sb, "t.%s = %s\n", perm[i], initVals[i])
				}
			} else {
				sb.WriteString("local t = { ")
				if forceDict {
					sb.WriteString("[false] = true, ")
				}
				for i := 0; i < nInit; i++ {
					if i > 0 {
						sb.WriteString(", ")
					}
					fmt.Fprintf(&sb, "%s = %s", perm[i], initVals[i])
				}
				sb.WriteString(" }\n")
				if forceDict {
					sb.WriteString("t[false] = nil\n")
				}
			}
			if useMT {
				sb.WriteString(`setmetatable(t, {
					__index = function(o, k) idx = idx + 1; return "fb:" .. k end,
					__newindex = function(o, k, val) ni = ni + 1; rawset(o, k, val) end,
				})
`)
			}
			for i := 0; i < nAdd && nInit+i < len(perm); i++ {
				fmt.Fprintf(&sb, "t.%s = %s\n", perm[nInit+i], addVals[i])
			}
			// Wrap reads in a helper called in a Lua loop so the EXACT SAME PCs execute
			// miss -> IC hit -> post-mutation invalidation -> IC hit.
			sb.WriteString("local out = {}\nlocal function readAll(o)\n")
			for _, k := range keys {
				fmt.Fprintf(&sb, "out[#out+1] = tostring(o.%s)\n", k)
			}
			sb.WriteString("end\nfor pass = 1, 3 do readAll(t) end\n")
			// Delete one key, re-read through the same PCs, re-write, re-read, count pairs.
			fmt.Fprintf(&sb, "t.%s = nil\nreadAll(t)\n", perm[delIdx])
			fmt.Fprintf(&sb, "t.%s = %s\nreadAll(t)\n", perm[delIdx], reAddVal)
			sb.WriteString("local cnt = 0\nfor k, val in pairs(t) do cnt = cnt + 1 end\n")
			sb.WriteString("out[#out+1] = tostring(cnt)\nout[#out+1] = tostring(idx)\nout[#out+1] = tostring(ni)\n")
			sb.WriteString("return table.concat(out, ',')\n")
			return sb.String()
		}

		shapeOut, err := runScript(gen(false), useGob)
		if err != nil {
			t.Fatalf("case %d shape err: %v\nsrc:\n%s", tc, err, gen(false))
		}
		dictOut, err := runScript(gen(true), false)
		if err != nil {
			t.Fatalf("case %d dict err: %v", tc, err)
		}
		if shapeOut != dictOut {
			t.Fatalf("case %d mismatch (useEmpty=%v useMT=%v useGob=%v):\nshape=%s\ndict =%s\nsrc:\n%s",
				tc, useEmpty, useMT, useGob, shapeOut, dictOut, gen(false))
		}
	}
}
