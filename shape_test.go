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
		if got := unsafe.Sizeof(LState{}); got != 352 {
			t.Fatalf("LState size = %d, want 352", got)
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
	} else {
		if got := unsafe.Sizeof(LState{}); got != 216 {
			t.Fatalf("32-bit LState size = %d, want 216", got)
		}
	}
	if got := unsafe.Offsetof(fieldICTable{}.entries); got != 0 {
		t.Fatalf("fieldICTable.entries offset = %d, want 0", got)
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
	for i := range emptyFieldIC.entries {
		if emptyFieldIC.entries[i] != (fieldIC{}) || emptyFieldIC.aux[i] != 0 {
			t.Fatalf("emptyFieldIC[%d] was mutated: entry=%+v aux=%d", i, emptyFieldIC.entries[i], emptyFieldIC.aux[i])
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
		for i := range Lenv.ic.entries {
			ic := &Lenv.ic.entries[i]
			if (ic.data&icModeMask) == icModeShape && ic.protoID == runProto.icID && ic.a == envRec.record.shapeID {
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
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if (ic.data&icModeMask) == icModeShape &&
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
		for i := range L.ic.entries {
			ic := &L.ic.entries[i]
			if (ic.data & icModeMask) != icModeShape {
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
		for i := range Ltr.ic.entries {
			ic := &Ltr.ic.entries[i]
			if ic.protoID == setZFn.Proto.icID && (ic.data&icModeMask) == icModeTransition {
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

// ---------------------------------------------------------------------------
// Phase 3: 2-way Proto Method IC, _G Fast Path, and MaxTableGetLoop Guards
// ---------------------------------------------------------------------------

func TestProtoICMonoPolyAndGetKS(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Monomorphic OOP with `function Vec:dot(...)` keeps Vec as a Shape table
	// and installs icModeProto on OP_SELF.
	fn, err := L.LoadString(`
		local Vec = {}
		Vec.__index = Vec
		function Vec:dot(other)
			return self.x * other.x + self.y * other.y
		end
		local v1 = setmetatable({ x = 3, y = 4 }, Vec)
		local v2 = setmetatable({ x = 2, y = 5 }, Vec)
		local function run()
			local s = 0
			for i = 1, 20 do
				s = s + v1:dot(v2)
			end
			return s
		end
		return run(), Vec, v1, run
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn)
	if err := L.PCall(0, 4, nil); err != nil {
		t.Fatal(err)
	}
	runFn := L.Get(-1).(*LFunction)
	v1Tbl := L.Get(-2).(*LTable)
	vecTbl := L.Get(-3).(*LTable)
	gotSum := L.Get(-4).(LNumber)
	L.Pop(4)
	if gotSum != 520 {
		t.Fatalf("got sum = %v, want 520", gotSum)
	}
	if vecTbl.record == nil {
		t.Fatalf("expected Vec defined with `function Vec:dot` to remain a Shape table")
	}
	if v1Tbl.record == nil {
		t.Fatalf("expected v1 to be a Shape table")
	}
	wantPair := (v1Tbl.record.shapeID << 32) | vecTbl.record.shapeID
	foundMono := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == runFn.Proto.icID && (ic.data&icModeMask) == icModeProto && ic.a == wantPair && ic.b == 0 {
			foundMono = true
			break
		}
	}
	if !foundMono {
		t.Fatalf("expected 1-way icModeProto entry for (v1, Vec) pair %x", wantPair)
	}

	// 2. Polymorphic 2-way OOP (1:1 alternating, 1:4 skewed, recursive tree) caches both pairs.
	fn2, err := L.LoadString(`
		local Sphere = {}
		function Sphere:new(r)
			self.__index = self
			return setmetatable({ r = r }, self)
		end
		function Sphere:eval(k)
			return self.r * k
		end

		local Group = {}
		function Group:new(children)
			self.__index = self
			return setmetatable({ tag = 1, children = children }, self)
		end
		function Group:eval(k)
			local s = 0
			for _, c in ipairs(self.children) do
				s = s + c:eval(k)
			end
			return s
		end

		local s1 = Sphere:new(2)
		local s2 = Sphere:new(3)
		local gLeaf = Group:new({ s1, s2 })
		local gRoot = Group:new({ s1, gLeaf, gLeaf, gLeaf, gLeaf })

		local function polyAlt(a, b)
			local s = 0
			local arr = { a, b }
			for i = 1, 20 do
				for j = 1, 2 do
					s = s + arr[j]:eval(2)
				end
			end
			return s
		end

		local altSum = polyAlt(s1, gLeaf)
		local recSum = 0
		for i = 1, 10 do
			recSum = recSum + gRoot:eval(3)
		end
		return altSum, recSum, Sphere, Group, s1, gLeaf, polyAlt
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn2)
	if err := L.PCall(0, 7, nil); err != nil {
		t.Fatal(err)
	}
	polyAltFn := L.Get(-1).(*LFunction)
	gLeaf := L.Get(-2).(*LTable)
	s1 := L.Get(-3).(*LTable)
	groupMT := L.Get(-4).(*LTable)
	sphereMT := L.Get(-5).(*LTable)
	recSum := L.Get(-6).(LNumber)
	altSum := L.Get(-7).(LNumber)
	L.Pop(7)
	if altSum != 280 {
		t.Fatalf("altSum = %v, want 280", altSum)
	}
	if recSum != 660 {
		t.Fatalf("recSum = %v, want 660", recSum)
	}
	if sphereMT.record == nil || groupMT.record == nil {
		t.Fatalf("expected Sphere and Group metatables to stay Shape tables")
	}
	pairS := (s1.record.shapeID << 32) | sphereMT.record.shapeID
	pairG := (gLeaf.record.shapeID << 32) | groupMT.record.shapeID
	if pairS == pairG {
		t.Fatalf("test setup error: expected distinct (recv, mt) pairs")
	}
	foundPoly2 := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == polyAltFn.Proto.icID && (ic.data&icModeMask) == icModeProto &&
			((ic.a == pairS && ic.b == pairG) || (ic.a == pairG && ic.b == pairS)) {
			foundPoly2 = true
			break
		}
	}
	if !foundPoly2 {
		t.Fatalf("expected 2-way icModeProto entry caching both Sphere and Group pairs")
	}

	// 3. OP_GETTABLEKS inherited property caches icModeProto too.
	fn3, err := L.LoadString(`
		local Cfg = { DEFAULT_SPEED = 42 }
		Cfg.__index = Cfg
		local inst = setmetatable({ x = 1 }, Cfg)
		local function readSpeed(o)
			return o.DEFAULT_SPEED
		end
		local s = 0
		for i = 1, 10 do
			s = s + readSpeed(inst)
		end
		return s, Cfg, inst, readSpeed
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn3)
	if err := L.PCall(0, 4, nil); err != nil {
		t.Fatal(err)
	}
	readSpeedFn := L.Get(-1).(*LFunction)
	instTbl := L.Get(-2).(*LTable)
	cfgTbl := L.Get(-3).(*LTable)
	speedSum := L.Get(-4).(LNumber)
	L.Pop(4)
	if speedSum != 420 {
		t.Fatalf("speedSum = %v, want 420", speedSum)
	}
	pairCfg := (instTbl.record.shapeID << 32) | cfgTbl.record.shapeID
	foundGetKS := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == readSpeedFn.Proto.icID && (ic.data&icModeMask) == icModeProto && ic.a == pairCfg {
			foundGetKS = true
			break
		}
	}
	if !foundGetKS {
		t.Fatalf("expected OP_GETTABLEKS to install icModeProto for inherited field")
	}
}

func TestProtoICPoly3Toggle(t *testing.T) {
	L := NewState()
	defer L.Close()

	fn, err := L.LoadString(`
		local A, B, C = {}, {}, {}
		A.__index, B.__index, C.__index = A, B, C
		function A:val() return 10 end
		function B:val() return 20 end
		function C:val() return 30 end

		local oa = setmetatable({ a = 1 }, A)
		local ob = setmetatable({ b = 1 }, B)
		local oc = setmetatable({ c = 1 }, C)

		local function callVal(o) return o:val() end

		-- Warm with A and B, then transition permanently to B and C.
		for i = 1, 10 do
			assert(callVal(oa) == 10)
			assert(callVal(ob) == 20)
		end
		for i = 1, 20 do
			assert(callVal(ob) == 20)
			assert(callVal(oc) == 30)
		end
		return callVal, ob, oc, B, C
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn)
	if err := L.PCall(0, 5, nil); err != nil {
		t.Fatal(err)
	}
	mtC := L.Get(-1).(*LTable)
	mtB := L.Get(-2).(*LTable)
	oc := L.Get(-3).(*LTable)
	ob := L.Get(-4).(*LTable)
	callValFn := L.Get(-5).(*LFunction)
	L.Pop(5)

	pairB := (ob.record.shapeID << 32) | mtB.record.shapeID
	pairC := (oc.record.shapeID << 32) | mtC.record.shapeID
	found := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == callValFn.Proto.icID && (ic.data&icModeMask) == icModeProto &&
			((ic.a == pairB && ic.b == pairC) || (ic.a == pairC && ic.b == pairB)) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected 2-way Proto IC toggle to converge on {B, C} after A becomes stale")
	}
}

func TestProtoICUpgradeHotReplaceAndPartialInvalidation(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. MustBeNil (single-way low-prio Shape IC) immediately upgrades to icModeProto
	// once a self-index metatable is attached.
	fn1, err := L.LoadString(`
		local obj = { x = 1 }
		local function readM(o) return o.method end
		for i = 1, 10 do
			assert(readM(obj) == nil)
		end
		local mt = {}
		mt.__index = mt
		function mt:method() return 42 end
		setmetatable(obj, mt)
		assert(readM(obj)(obj) == 42)
		return readM, obj, mt
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn1)
	if err := L.PCall(0, 3, nil); err != nil {
		t.Fatal(err)
	}
	mt1 := L.Get(-1).(*LTable)
	obj1 := L.Get(-2).(*LTable)
	readM1 := L.Get(-3).(*LFunction)
	L.Pop(3)
	pair1 := (obj1.record.shapeID << 32) | mt1.record.shapeID
	upgraded := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == readM1.Proto.icID && (ic.data&icModeMask) == icModeProto && ic.a == pair1 {
			upgraded = true
			break
		}
	}
	if !upgraded {
		t.Fatalf("expected single-way MustBeNil site to immediately upgrade to icModeProto")
	}

	// 2. Hot method overwrite -> immediate visibility; method deletion -> bounded 4-miss
	// downgrade to MustBeNil; method restoration -> immediate re-promotion to icModeProto.
	fn2, err := L.LoadString(`
		local M = {}
		M.__index = M
		function M:run() return 1 end
		local o = setmetatable({ x = 1 }, M)
		local function getRun(x) return x.run end
		for i = 1, 10 do
			assert(getRun(o)(o) == 1)
		end
		M.run = function(self) return 2 end
		assert(getRun(o)(o) == 2)
		M.run = nil
		return getRun, o, M
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn2)
	if err := L.PCall(0, 3, nil); err != nil {
		t.Fatal(err)
	}
	m2 := L.Get(-1).(*LTable)
	o2 := L.Get(-2).(*LTable)
	getRun2 := L.Get(-3).(*LFunction)
	L.Pop(3)
	// Misses 1..3 return nil accurately while bounded hysteresis preserves Proto;
	// miss 4 cleanly downgrades the 1-way Proto IC to MustBeNil.
	hasProtoMode := func(protoID uint64) bool {
		for i := range L.ic.entries {
			ic := &L.ic.entries[i]
			if ic.protoID == protoID && (ic.data&icModeMask) == icModeProto {
				return true
			}
		}
		return false
	}
	for miss := 1; miss <= 4; miss++ {
		L.Push(getRun2)
		L.Push(o2)
		if err := L.PCall(1, 1, nil); err != nil {
			t.Fatal(err)
		}
		if L.Get(-1) != LNil {
			t.Fatalf("deletion miss %d returned %v, want nil", miss, L.Get(-1))
		}
		L.Pop(1)
		if miss <= 3 && !hasProtoMode(getRun2.Proto.icID) {
			t.Fatalf("expected Proto IC preserved through miss %d of 4-miss hysteresis", miss)
		}
	}
	downgraded := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == getRun2.Proto.icID && (ic.data&icModeMask) == icModeShape &&
			ic.a == o2.record.shapeID && (ic.data&icSlotMask) == icSlotMissing &&
			(ic.data&icShapeProtoDemoted) != 0 {
			downgraded = true
			break
		}
	}
	if !downgraded {
		t.Fatalf("expected 1-way Proto IC to downgrade to demoted MustBeNil on 4th miss after method deletion")
	}
	// Restore M.run and verify demoted MustBeNil waits 4 calls before re-promoting to icModeProto
	// (preventing 1:4 same-layout churn), while returning the restored method immediately on call 1.
	m2.RawSetString("run", L.NewFunction(func(L *LState) int {
		L.Push(LNumber(3))
		return 1
	}))
	for rep := 1; rep <= 4; rep++ {
		L.Push(getRun2)
		L.Push(o2)
		if err := L.PCall(1, 1, nil); err != nil {
			t.Fatal(err)
		}
		restoredFn := L.Get(-1)
		L.Pop(1)
		L.Push(restoredFn)
		L.Push(o2)
		if err := L.PCall(1, 1, nil); err != nil {
			t.Fatal(err)
		}
		if got := L.Get(-1); got != LNumber(3) {
			t.Fatalf("restored method rep %d returned %v, want 3", rep, got)
		}
		L.Pop(1)
		if rep <= 3 && hasProtoMode(getRun2.Proto.icID) {
			t.Fatalf("expected demoted MustBeNil to hold off re-promotion on rep %d/4", rep)
		}
	}
	pair2 := (o2.record.shapeID << 32) | m2.record.shapeID
	repromoted := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == getRun2.Proto.icID && (ic.data&icModeMask) == icModeProto && ic.a == pair2 {
			repromoted = true
			break
		}
	}
	if !repromoted {
		t.Fatalf("expected demoted MustBeNil to re-promote to icModeProto on 4th restored call")
	}

	// 3. Partial way invalidation on a 2-way Proto IC: deleting way 0 preserves way 1 (and vice versa) on miss 4.
	for _, deleteWay := range []int{0, 1} {
		L2 := NewState()
		fn3, err := L2.LoadString(`
			local A, B = {}, {}
			A.__index, B.__index = A, B
			function A:run() return 11 end
			function B:run() return 22 end
			local oa = setmetatable({ a = 1 }, A)
			local ob = setmetatable({ b = 2 }, B)
			local function get(x) return x.run end
			for i = 1, 10 do
				assert(get(oa)(oa) == 11)
				assert(get(ob)(ob) == 22)
			end
			return get, oa, ob, A, B
		`)
		if err != nil {
			L2.Close()
			t.Fatal(err)
		}
		L2.Push(fn3)
		if err := L2.PCall(0, 5, nil); err != nil {
			L2.Close()
			t.Fatal(err)
		}
		mtB := L2.Get(-1).(*LTable)
		mtA := L2.Get(-2).(*LTable)
		ob := L2.Get(-3).(*LTable)
		oa := L2.Get(-4).(*LTable)
		getFn := L2.Get(-5).(*LFunction)
		L2.Pop(5)

		var targetObj, targetMT, survivorObj, survivorMT *LTable
		if deleteWay == 0 {
			targetObj, targetMT = oa, mtA
			survivorObj, survivorMT = ob, mtB
		} else {
			targetObj, targetMT = ob, mtB
			survivorObj, survivorMT = oa, mtA
		}
		targetMT.RawSetString("run", LNil)
		for miss := 1; miss <= 4; miss++ {
			L2.Push(getFn)
			L2.Push(targetObj)
			if err := L2.PCall(1, 1, nil); err != nil {
				L2.Close()
				t.Fatal(err)
			}
			if L2.Get(-1) != LNil {
				L2.Close()
				t.Fatalf("deleteWay=%d miss %d: expected nil after deleting method", deleteWay, miss)
			}
			L2.Pop(1)
		}
		survivorPair := (survivorObj.record.shapeID << 32) | survivorMT.record.shapeID
		preserved := false
		for i := range L2.ic.entries {
			ic := &L2.ic.entries[i]
			if ic.protoID == getFn.Proto.icID && (ic.data&icModeMask) == icModeProto &&
				ic.a == survivorPair && ic.b == 0 {
				preserved = true
				break
			}
		}
		if !preserved {
			L2.Close()
			t.Fatalf("deleteWay=%d: expected surviving Proto way %x to remain in way 0 after 4th miss", deleteWay, survivorPair)
		}
		L2.Close()
	}
}

func TestProtoICOwnNilAndOwnOverride(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Own nil slot ({ x=1, dot=nil }) must NEVER install icModeProto, so later
	// setting obj.dot takes effect immediately.
	fn, err := L.LoadString(`
		local M = {}
		M.__index = M
		function M:dot() return "proto" end
		local obj = setmetatable({ x = 1, dot = nil }, M)
		local function callDot(o) return o:dot() end
		for i = 1, 10 do
			assert(callDot(obj) == "proto")
		end
		return callDot, obj
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn)
	if err := L.PCall(0, 2, nil); err != nil {
		t.Fatal(err)
	}
	obj := L.Get(-1).(*LTable)
	callDot := L.Get(-2).(*LFunction)
	L.Pop(2)
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == callDot.Proto.icID && (ic.data&icModeMask) == icModeProto {
			t.Fatalf("own nil slot must never install icModeProto")
		}
	}
	obj.RawSetString("dot", L.NewFunction(func(L *LState) int {
		L.Push(LString("own"))
		return 1
	}))
	L.Push(callDot)
	L.Push(obj)
	if err := L.PCall(1, 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := L.Get(-1); got != LString("own") {
		t.Fatalf("got %v, want own", got)
	}
	L.Pop(1)

	// 2. Dynamically adding an own method to an object that warmed icModeProto
	// transitions its shapeID and overrides the prototype immediately.
	if err := L.DoString(`
		local M = {}
		M.__index = M
		function M:ping() return "proto" end
		local o = setmetatable({ x = 1 }, M)
		local function callPing(t) return t:ping() end
		for i = 1, 10 do
			assert(callPing(o) == "proto")
		end
		o.ping = function() return "override" end
		assert(callPing(o) == "override")
		o.ping = nil
		assert(callPing(o) == "proto")
	`); err != nil {
		t.Fatal(err)
	}
}

func TestProtoICMixedSitesAndNoCrossPCInterference(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Mixed own-field Shape + inherited Proto at same PC (1:1, 1:4, 4:1, phase shift).
	if err := L.DoString(`
		local M = {}
		M.__index = M
		function M:run() return 1 end
		local a = setmetatable({ x = 1 }, M)
		local b = { x = 2, run = function(self) return 2 end }
		local function invoke(o) return o:run() end
		-- 1:1
		for i = 1, 40 do
			assert(invoke(a) == 1)
			assert(invoke(b) == 2)
		end
		-- 1:4
		for i = 1, 20 do
			assert(invoke(a) == 1)
			for j = 1, 4 do assert(invoke(b) == 2) end
		end
		-- 4:1
		for i = 1, 20 do
			for j = 1, 4 do assert(invoke(a) == 1) end
			assert(invoke(b) == 2)
		end
		-- Phase shift to Proto
		for i = 1, 20 do
			assert(invoke(a) == 1)
		end
	`); err != nil {
		t.Fatal(err)
	}

	// 2. Dual-site Dict+Proto anti-lockout test: site A switching permanently to Proto
	// must NOT be starved by Dict/Proto churn at site B.
	fn, err := L.LoadString(`
		local M = {}
		M.__index = M
		function M:val() return 10 end
		local p = setmetatable({ x = 1 }, M)
		local d = { [false] = true }
		d.val = function() return 20 end
		local function siteA(o) return o:val() end
		local function siteB(o) return o:val() end

		-- Prime both sites with Dictionary first.
		assert(siteA(d) == 20)
		assert(siteB(d) == 20)

		-- Run adversarial phase pattern that would lock out a shared 2-bit tick counter.
		for round = 1, 32 do
			assert(siteA(p) == 10)
			assert(siteB(p) == 10)
			assert(siteA(p) == 10)
			assert(siteB(p) == 10)
			for k = 1, 4 do
				assert(siteB(d) == 20)
			end
		end
		return siteA, p, M
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn)
	if err := L.PCall(0, 3, nil); err != nil {
		t.Fatal(err)
	}
	mt := L.Get(-1).(*LTable)
	pTbl := L.Get(-2).(*LTable)
	siteAFn := L.Get(-3).(*LFunction)
	L.Pop(3)
	pair := (pTbl.record.shapeID << 32) | mt.record.shapeID
	foundA := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == siteAFn.Proto.icID && (ic.data&icModeMask) == icModeProto && ic.a == pair {
			foundA = true
			break
		}
	}
	if !foundA {
		t.Fatalf("site A failed to acquire icModeProto (cross-PC interference detected)")
	}

	// 3. Proto:Dict 1:4 ({P, D, D, D, D}) must NOT fall into a 0%-hit thrashing loop:
	// symmetric 4-miss hysteresis keeps Dict active across single P visits so D hits.
	fnPD, err := L.LoadString(`
		local M = {}
		M.__index = M
		function M:eval() return 1 end
		local p = setmetatable({ x = 1 }, M)
		local d = { [false] = 2 }
		d.eval = function(self) return 2 end
		local function callEval(o) return o:eval() end
		-- Prime Dict IC.
		assert(callEval(d) == 2)
		-- Single P visit must NOT immediately evict Dict IC.
		assert(callEval(p) == 1)
		return callEval, d, p
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fnPD)
	if err := L.PCall(0, 3, nil); err != nil {
		t.Fatal(err)
	}
	pPD := L.Get(-1).(*LTable)
	dPD := L.Get(-2).(*LTable)
	callEvalPD := L.Get(-3).(*LFunction)
	L.Pop(3)
	stillDict := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == callEvalPD.Proto.icID && (ic.data&icModeMask) == icModeDict && ic.a == dPD.icID {
			stillDict = true
			break
		}
	}
	if !stillDict {
		t.Fatalf("expected active Dict IC to survive a single Proto visit (1:4 Proto:Dict anti-thrash)")
	}
	// 3 more consecutive P visits (4th total) must promote cleanly to Proto IC.
	for i := 0; i < 3; i++ {
		L.Push(callEvalPD)
		L.Push(pPD)
		if err := L.PCall(1, 1, nil); err != nil {
			t.Fatal(err)
		}
		L.Pop(1)
	}
	promotedPD := false
	for i := range L.ic.entries {
		ic := &L.ic.entries[i]
		if ic.protoID == callEvalPD.Proto.icID && (ic.data&icModeMask) == icModeProto {
			promotedPD = true
			break
		}
	}
	if !promotedPD {
		t.Fatalf("expected 4 sustained Proto misses against Dict IC to promote to icModeProto")
	}

	// 4. Same-layout metatables with different __index instances (M self-index vs N non-self):
	// (a) single N visit must NOT wipe Proto IC (verified immediately after getX(d), BEFORE getX(p));
	// (b) sustained 1:4 {P, N, N, N, N} must demote on 4th N and stay in MustBeNil across single P visits.
	fnSame, err := L.LoadString(`
		local M = { x = 1, __index = nil }
		M.__index = M
		local N = { x = 2, __index = { x = 42 } }
		local p = setmetatable({ a = 1 }, M)
		local d = setmetatable({ a = 2 }, N)
		local function getX(o) return o.x end
		for i = 1, 6 do assert(getX(p) == 1) end
		assert(getX(d) == 42)
		return getX, p, d, M, N
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fnSame)
	if err := L.PCall(0, 5, nil); err != nil {
		t.Fatal(err)
	}
	nSame := L.Get(-1).(*LTable)
	mSame := L.Get(-2).(*LTable)
	dSame := L.Get(-3).(*LTable)
	pSame := L.Get(-4).(*LTable)
	getXSame := L.Get(-5).(*LFunction)
	L.Pop(5)
	if mSame.record == nil || nSame.record == nil || mSame.record.shapeID != nSame.record.shapeID {
		t.Fatalf("test setup error: expected M and N to share identical shapeID")
	}
	pairSame := (pSame.record.shapeID << 32) | mSame.record.shapeID
	findSameEntry := func() *fieldIC {
		for i := range L.ic.entries {
			if L.ic.entries[i].protoID == getXSame.Proto.icID {
				return &L.ic.entries[i]
			}
		}
		return nil
	}
	icSame := findSameEntry()
	if icSame == nil || (icSame.data&icModeMask) != icModeProto || icSame.a != pairSame {
		t.Fatalf("expected same-shape Proto IC to survive a single non-self instance visit immediately after getX(d)")
	}
	// 3 more N visits (4 total) demote to MustBeNil | icShapeProtoDemoted.
	for rep := 0; rep < 3; rep++ {
		L.Push(getXSame)
		L.Push(dSame)
		if err := L.PCall(1, 1, nil); err != nil {
			t.Fatal(err)
		}
		if L.Get(-1) != LNumber(42) {
			t.Fatalf("getX(d) = %v, want 42", L.Get(-1))
		}
		L.Pop(1)
	}
	icSame = findSameEntry()
	if icSame == nil || (icSame.data&icModeMask) != icModeShape || (icSame.data&icShapeProtoDemoted) == 0 {
		t.Fatalf("expected 4th N visit to demote Proto IC to MustBeNil with icShapeProtoDemoted")
	}
	// Single P visit in a 1:4 {P, N, N, N, N} cycle must NOT immediately re-promote to icModeProto.
	L.Push(getXSame)
	L.Push(pSame)
	if err := L.PCall(1, 1, nil); err != nil {
		t.Fatal(err)
	}
	if L.Get(-1) != LNumber(1) {
		t.Fatalf("getX(p) = %v, want 1", L.Get(-1))
	}
	L.Pop(1)
	icSame = findSameEntry()
	if icSame == nil || (icSame.data&icModeMask) != icModeShape || (icSame.data&icShapeProtoDemoted) == 0 {
		t.Fatalf("expected demoted MustBeNil to stay in Shape mode on single P visit (1:4 cooldown)")
	}

	// 5. Dual-site zero cross-PC interference with idxA != idxB && (idxA&15) == (idxB&15):
	// site B churning between two Dict tables must NOT delay site A's exact 4-call promotion to Proto.
	{
		if err := L.DoString(`
			MCross = {}
			MCross.__index = MCross
			function MCross:val() return 10 end
			PCross = setmetatable({ x = 1 }, MCross)
			D1Cross = { [false] = 1 }; D1Cross.val = function() return 21 end
			D2Cross = { [false] = 2 }; D2Cross.val = function() return 22 end
		`); err != nil {
			t.Fatal(err)
		}
		pCross := L.GetGlobal("PCross")
		d1Cross := L.GetGlobal("D1Cross")
		d2Cross := L.GetGlobal("D2Cross")
		findSelfIdx := func(p *FunctionProto) (uint64, bool) {
			for pc, inst := range p.Code {
				if opGetOpCode(inst) == OP_SELF {
					return ((p.icID << 4) ^ p.icID ^ uint64(pc+1)) & fieldICMask, true
				}
			}
			return 0, false
		}
		var fnA, fnB *LFunction
		var idxA, idxB uint64
		byMod16 := make(map[uint64]struct {
			fn  *LFunction
			idx uint64
		})
		for i := 0; i < 600 && fnB == nil; i++ {
			f, err := L.LoadString(`local o = ...; return o:val()`)
			if err != nil {
				t.Fatal(err)
			}
			idx, ok := findSelfIdx(f.Proto)
			if !ok {
				continue
			}
			if prev, hit := byMod16[idx&15]; hit && prev.idx != idx {
				fnA, idxA = prev.fn, prev.idx
				fnB, idxB = f, idx
			} else {
				byMod16[idx&15] = struct {
					fn  *LFunction
					idx uint64
				}{f, idx}
			}
		}
		if fnA == nil || fnB == nil || idxA == idxB || (idxA&15) != (idxB&15) {
			t.Fatalf("failed to find distinct IC slots sharing low 4 bits")
		}
		call1 := func(f *LFunction, arg LValue) LValue {
			L.Push(f)
			L.Push(arg)
			if err := L.PCall(1, 1, nil); err != nil {
				t.Fatal(err)
			}
			v := L.Get(-1)
			L.Pop(1)
			return v
		}
		// Prime both sites with Dict.
		if call1(fnA, d1Cross) != LNumber(21) || call1(fnB, d1Cross) != LNumber(21) {
			t.Fatalf("prime failed")
		}
		// Interleave 3 Proto calls on A with heavy Dict-Dict churn on B (previously reset shared nibble).
		for step := 1; step <= 4; step++ {
			if call1(fnA, pCross) != LNumber(10) {
				t.Fatalf("siteA step %d failed", step)
			}
			// Churn site B between two distinct Dict tables (triggers storeDictFieldIC every call).
			if call1(fnB, d2Cross) != LNumber(22) || call1(fnB, d1Cross) != LNumber(21) {
				t.Fatalf("siteB churn failed")
			}
			modeA := L.ic.entries[idxA].data & icModeMask
			if step <= 3 && modeA != icModeDict {
				t.Fatalf("siteA promoted early on step %d", step)
			}
			if step == 4 && modeA != icModeProto {
				t.Fatalf("siteA failed to promote on exact 4th call (mode=%x) due to siteB churn (idxA=%d idxB=%d)", modeA, idxA, idxB)
			}
		}
	}

	// 6. 4:4 Proto:Dict adaptive backoff: PPPPDDDD must escalate backoff and hold mode across a 4-call burst.
	{
		fn44, err := L.LoadString(`
			local M = {}
			M.__index = M
			function M:eval() return 1 end
			local p = setmetatable({ x = 1 }, M)
			local d = { [false] = 2 }
			d.eval = function() return 2 end
			local items = { p, p, p, p, d, d, d, d }
			local function runOne(o) return o:eval() end
			for iter = 1, 16 do
				for i = 1, 8 do
					local got = runOne(items[i])
					assert((i <= 4 and got == 1) or (i > 4 and got == 2))
				end
			end
			return runOne, p, d
		`)
		if err != nil {
			t.Fatal(err)
		}
		L.Push(fn44)
		if err := L.PCall(0, 3, nil); err != nil {
			t.Fatal(err)
		}
		d44 := L.Get(-1).(*LTable)
		p44 := L.Get(-2).(*LTable)
		runOne44 := L.Get(-3).(*LFunction)
		L.Pop(3)
		var slot44 int = -1
		for i := range L.ic.entries {
			if L.ic.entries[i].protoID == runOne44.Proto.icID {
				slot44 = i
				break
			}
		}
		if slot44 < 0 {
			t.Fatalf("expected IC entry for runOne44")
		}
		if backoff := L.ic.aux[slot44] >> 6; backoff < 2 {
			t.Fatalf("expected 4:4 Proto:Dict backoff level >= 2 after 16 cycles, got %d (aux=0x%02x)", backoff, L.ic.aux[slot44])
		}
		// Run a 4-call burst of the non-cached mode and confirm mode does NOT flip every 4 calls.
		modeBefore := L.ic.entries[slot44].data & icModeMask
		altArg := LValue(p44)
		if modeBefore == icModeProto {
			altArg = d44
		}
		L.ic.aux[slot44] &^= 0x3f // align start of burst
		for i := 0; i < 4; i++ {
			L.Push(runOne44)
			L.Push(altArg)
			if err := L.PCall(1, 1, nil); err != nil {
				t.Fatal(err)
			}
			L.Pop(1)
		}
		if gotMode := L.ic.entries[slot44].data & icModeMask; gotMode != modeBefore {
			t.Fatalf("4:4 adaptive backoff still flipped on a single 4-call burst (before=%x after=%x)", modeBefore, gotMode)
		}
	}

	// 7. Independent per-way failure counters in 2-way icModeProto:
	// (a) 3 fails on way 0 + 1 fail on way 1 must NOT evict way 1;
	// (b) 3 unrelated missing/overflow reads + 1 fail on way 1 must NOT evict way 1.
	{
		L2 := NewState()
		defer L2.Close()
		fnInd, err := L2.LoadString(`
			local A, B = {}, {}
			A.__index, B.__index = A, B
			function A:run() return 11 end
			function B:run() return 22 end
			local oa = setmetatable({ a = 1 }, A)
			local ob = setmetatable({ b = 2 }, B)
			local oMiss = { z = 9 }
			local function getRun(x) return x.run end
			for i = 1, 10 do
				assert(getRun(oa)(oa) == 11)
				assert(getRun(ob)(ob) == 22)
			end
			return getRun, oa, ob, oMiss, A, B
		`)
		if err != nil {
			t.Fatal(err)
		}
		L2.Push(fnInd)
		if err := L2.PCall(0, 6, nil); err != nil {
			t.Fatal(err)
		}
		mtB := L2.Get(-1).(*LTable)
		mtA := L2.Get(-2).(*LTable)
		oMiss := L2.Get(-3).(*LTable)
		ob := L2.Get(-4).(*LTable)
		oa := L2.Get(-5).(*LTable)
		getRun := L2.Get(-6).(*LFunction)
		L2.Pop(6)

		pairA := (oa.record.shapeID << 32) | mtA.record.shapeID
		pairB := (ob.record.shapeID << 32) | mtB.record.shapeID
		findIndIC := func() *fieldIC {
			for i := range L2.ic.entries {
				if L2.ic.entries[i].protoID == getRun.Proto.icID {
					return &L2.ic.entries[i]
				}
			}
			return nil
		}
		icInd := findIndIC()
		if icInd == nil || (icInd.data&icModeMask) != icModeProto || icInd.a != pairA || icInd.b != pairB {
			t.Fatalf("setup error: expected 2-way Proto IC with way0=A way1=B, got %+v", icInd)
		}
		// (a) Delete both A.run and B.run temporarily, trigger 3 misses on way 0 + 1 miss on way 1.
		savedA := mtA.RawGetString("run")
		savedB := mtB.RawGetString("run")
		mtA.RawSetString("run", LNil)
		mtB.RawSetString("run", LNil)
		for i := 0; i < 3; i++ {
			L2.Push(getRun)
			L2.Push(oa)
			if err := L2.PCall(1, 1, nil); err != nil {
				t.Fatal(err)
			}
			L2.Pop(1)
		}
		L2.Push(getRun)
		L2.Push(ob)
		if err := L2.PCall(1, 1, nil); err != nil {
			t.Fatal(err)
		}
		L2.Pop(1)
		icInd = findIndIC()
		if icInd == nil || (icInd.data&icModeMask) != icModeProto || icInd.a != pairA || icInd.b != pairB {
			t.Fatalf("3 way0 fails + 1 way1 fail prematurely evicted a way: %+v", icInd)
		}
		// (b) 3 unrelated missing reads + 1 more miss on way 1 (only 2nd fail on way 1!) must NOT evict way 1.
		for i := 0; i < 3; i++ {
			L2.Push(getRun)
			L2.Push(oMiss)
			if err := L2.PCall(1, 1, nil); err != nil {
				t.Fatal(err)
			}
			L2.Pop(1)
		}
		L2.Push(getRun)
		L2.Push(ob)
		if err := L2.PCall(1, 1, nil); err != nil {
			t.Fatal(err)
		}
		L2.Pop(1)
		icInd = findIndIC()
		if icInd == nil || (icInd.data&icModeMask) != icModeProto || icInd.a != pairA || icInd.b != pairB {
			t.Fatalf("3 unrelated missing reads + 2nd way1 fail prematurely evicted a way: %+v", icInd)
		}
		mtA.RawSetString("run", savedA)
		mtB.RawSetString("run", savedB)
	}
}

func TestProtoICMutationsInheritanceAndGoAPI(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Same receiver & metatable layout with different metatable instances/methods,
	// __index mutations (table -> other table -> function -> nil), setfenv SETGLOBAL
	// __index overwrite, __newindex redirect, reentrant __index, inheritance chain,
	// and Dictionary metatable (>32 methods & mixed key).
	if err := L.DoString(`
		-- Same layout, different metatables
		local M1 = {}
		M1.__index = M1
		function M1:who() return "M1" end
		local M2 = {}
		M2.__index = M2
		function M2:who() return "M2" end
		local o1 = setmetatable({ x = 1 }, M1)
		local o2 = setmetatable({ x = 2 }, M2)
		local function who(o) return o:who() end
		for i = 1, 10 do
			assert(who(o1) == "M1")
			assert(who(o2) == "M2")
		end

		-- Mutate __index: self -> other table -> function -> nil
		local Other = { who = function() return "Other" end }
		M1.__index = Other
		assert(who(o1) == "Other")
		M1.__index = function(t, k) return function() return "Func:" .. k end end
		assert(who(o1) == "Func:who")
		M1.__index = nil
		assert(o1.who == nil)
		M1.__index = M1
		assert(who(o1) == "M1")

		-- setfenv + SETGLOBAL overwriting __index
		local function flipIndex(v)
			__index = v
		end
		setfenv(flipIndex, M1)
		flipIndex(Other)
		assert(who(o1) == "Other")
		flipIndex(M1)
		assert(who(o1) == "M1")

		-- __newindex table redirect mutating prototype
		local proxy = setmetatable({}, { __newindex = M1 })
		proxy.who = function() return "Redirected" end
		assert(who(o1) == "Redirected")

		-- Reentrant __index callback mutating receiver shape, metatable, and method
		local MR = {}
		local target = setmetatable({ x = 1 }, MR)
		MR.__index = function(t, k)
			t.added = 99
			MR.__index = MR
			MR.k = function() return "after" end
			setmetatable(t, MR)
			return function() return "first" end
		end
		local function callK(t) return t:k() end
		assert(callK(target) == "first")
		assert(target.added == 99)
		for i = 1, 10 do
			assert(callK(target) == "after")
		end

		-- Multi-level inheritance chain: GrandParent -> Parent -> Child
		local GP = {}
		GP.__index = GP
		function GP:m() return "GP" end
		function GP:gpOnly() return "gpOnly" end
		local P = setmetatable({}, GP)
		P.__index = P
		function P:m() return "P" end
		local C = setmetatable({}, P)
		C.__index = C
		function C:m() return "C" end
		local inst = setmetatable({ x = 1 }, C)
		local function callM(t) return t:m() end
		local function callGP(t) return t:gpOnly() end
		for i = 1, 10 do
			assert(callM(inst) == "C")
			assert(callGP(inst) == "gpOnly")
		end
		C.m = nil
		for i = 1, 5 do assert(callM(inst) == "P") end
		P.m = nil
		for i = 1, 5 do assert(callM(inst) == "GP") end
		C.m = function() return "C2" end
		for i = 1, 5 do assert(callM(inst) == "C2") end

		-- Dictionary metatable (>32 fields and mixed key) with self __index
		local BigMT = { [false] = true }
		BigMT.__index = BigMT
		for i = 1, 40 do
			BigMT["f" .. i] = function() return i end
		end
		local bigObj = setmetatable({ x = 1 }, BigMT)
		local function callBig(o) return o:f37() end
		for i = 1, 10 do
			assert(callBig(bigObj) == 37)
		end
	`); err != nil {
		t.Fatal(err)
	}

	// 2. Direct Go mutation of LTable.Metatable (swap, LNil, non-table, typed-nil *LTable).
	fn, err := L.LoadString(`
		local M1 = {}
		M1.__index = M1
		function M1:tag() return "M1" end
		local M2 = {}
		M2.__index = M2
		function M2:tag() return "M2" end
		local o = setmetatable({ x = 1 }, M1)
		local function getTag(t) return t.tag end
		for i = 1, 10 do assert(getTag(o)(o) == "M1") end
		return getTag, o, M2
	`)
	if err != nil {
		t.Fatal(err)
	}
	L.Push(fn)
	if err := L.PCall(0, 3, nil); err != nil {
		t.Fatal(err)
	}
	mt2 := L.Get(-1).(*LTable)
	o := L.Get(-2).(*LTable)
	getTag := L.Get(-3).(*LFunction)
	L.Pop(3)

	o.Metatable = mt2
	L.Push(getTag)
	L.Push(o)
	if err := L.PCall(1, 1, nil); err != nil {
		t.Fatal(err)
	}
	resFn := L.Get(-1)
	L.Pop(1)
	L.Push(resFn)
	L.Push(o)
	if err := L.PCall(1, 1, nil); err != nil {
		t.Fatal(err)
	}
	if L.Get(-1) != LString("M2") {
		t.Fatalf("expected M2 after direct Go Metatable swap, got %v", L.Get(-1))
	}
	L.Pop(1)

	for _, badMT := range []LValue{LNil, LNumber(7), (*LTable)(nil)} {
		o.Metatable = badMT
		L.Push(getTag)
		L.Push(o)
		if err := L.PCall(1, 1, nil); err != nil {
			t.Fatalf("unexpected error for Metatable=%#v: %v", badMT, err)
		}
		if L.Get(-1) != LNil {
			t.Fatalf("expected nil for Metatable=%#v, got %v", badMT, L.Get(-1))
		}
		L.Pop(1)
	}
}

func TestProtoICMaxTableGetLoopAllPaths(t *testing.T) {
	orig := MaxTableGetLoop
	defer func() { MaxTableGetLoop = orig }()

	// Build a script covering:
	// 1. OP_SELF (Proto IC warm + cold)
	// 2. OP_GETTABLEKS (Proto IC, own-nil, Dict receiver)
	// 3. opGetGlobalShapeV (setfenv Shape env, cold + warm!)
	// 4. High-RK (>256 constants) OP_GETTABLEKS & OP_SELF
	// 5. Function __index (must succeed at MaxTableGetLoop == 1)
	// 6. Empty metatable without __index (must return nil at MaxTableGetLoop == 1)
	var sb strings.Builder
	sb.WriteString(`
		local M = {}
		M.__index = M
		M.v = 42
		function M:m() return 99 end

		local oShape = setmetatable({ x = 1 }, M)
		local oOwnNil = setmetatable({ x = 1, v = nil }, M)
		local oDict = setmetatable({ [false] = true }, M)
		local oFunc = setmetatable({ x = 1 }, { __index = function(t, k) return 77 end })
		local oNoIdx = setmetatable({ x = 1 }, {})

		function fSelf() return oShape:m() end
		function fGetKS() return oShape.v end
		function fOwnNil() return oOwnNil.v end
		function fDict() return oDict.v end
		function fFuncIdx() return oFunc.anything end
		function fNoIdx() return oNoIdx.anything end

		local envShape = setmetatable({ x = 1 }, M)
		function fEnvGlobal() return v end
		setfenv(fEnvGlobal, envShape)

		function fHighRKGet()
			local _p
	`)
	for i := 0; i < 270; i++ {
		fmt.Fprintf(&sb, "_p = 'pad_%d'\n", i)
	}
	sb.WriteString(`
			return oShape.v
		end

		function fHighRKSelf()
			local _p
	`)
	for i := 0; i < 270; i++ {
		fmt.Fprintf(&sb, "_p = 'spad_%d'\n", i)
	}
	sb.WriteString(`
			return oShape:m()
		end
	`)

	L := NewState()
	defer L.Close()
	if err := L.DoString(sb.String()); err != nil {
		t.Fatal(err)
	}

	callNum := func(name string) (LValue, error) {
		L.Push(L.GetGlobal(name))
		if err := L.PCall(0, 1, nil); err != nil {
			return LNil, err
		}
		v := L.Get(-1)
		L.Pop(1)
		return v, nil
	}

	tableIndexFns := []string{"fSelf", "fGetKS", "fOwnNil", "fDict", "fEnvGlobal", "fHighRKGet", "fHighRKSelf"}

	// Phase A: Cold calls with MaxTableGetLoop == 1 must ALL fail consistently on every call (1st, 2nd, 3rd).
	MaxTableGetLoop = 1
	for _, name := range tableIndexFns {
		for rep := 1; rep <= 3; rep++ {
			if v, err := callNum(name); err == nil {
				t.Fatalf("MaxTableGetLoop=1 cold %s rep %d succeeded with %v, want recursion error", name, rep, v)
			}
		}
	}
	// Function __index and missing __index still succeed at MaxTableGetLoop == 1.
	if v, err := callNum("fFuncIdx"); err != nil || v != LNumber(77) {
		t.Fatalf("MaxTableGetLoop=1 fFuncIdx = (%v, %v), want (77, nil)", v, err)
	}
	if v, err := callNum("fNoIdx"); err != nil || v != LNil {
		t.Fatalf("MaxTableGetLoop=1 fNoIdx = (%v, %v), want (nil, nil)", v, err)
	}

	// Phase B: Warm up all ICs at MaxTableGetLoop == 100.
	MaxTableGetLoop = 100
	for _, name := range tableIndexFns {
		for rep := 1; rep <= 6; rep++ {
			if _, err := callNum(name); err != nil {
				t.Fatalf("MaxTableGetLoop=100 warm %s rep %d err: %v", name, rep, err)
			}
		}
	}

	// Phase C: Runtime toggle 100 -> 1 with warm ICs must STILL error on every call.
	MaxTableGetLoop = 1
	for _, name := range tableIndexFns {
		for rep := 1; rep <= 3; rep++ {
			if v, err := callNum(name); err == nil {
				t.Fatalf("MaxTableGetLoop=1 warm %s rep %d bypassed limit and returned %v", name, rep, v)
			}
		}
	}

	// Phase D: Restore 1 -> 100 and verify everything succeeds again (and after IC clear).
	MaxTableGetLoop = 100
	for _, name := range tableIndexFns {
		if _, err := callNum(name); err != nil {
			t.Fatalf("MaxTableGetLoop=100 restored %s err: %v", name, err)
		}
	}
	*L.ic = fieldICTable{}
	for _, name := range tableIndexFns {
		if _, err := callNum(name); err != nil {
			t.Fatalf("MaxTableGetLoop=100 post-clear %s err: %v", name, err)
		}
	}
}

func TestProtoICColdCoroutineIDOverflowHighRKAndCollision(t *testing.T) {
	// 1. Cold coroutine with no immediate-IC-allocating ops shares emptyFieldIC for first 3 Proto calls.
	{
		L := NewState()
		defer L.Close()
		if err := L.DoString(`
			local M = {}
			M.__index = M
			function M:ping() return 42 end
			O = setmetatable({ x = 1 }, M)
		`); err != nil {
			t.Fatal(err)
		}
		oVal := L.GetGlobal("O")
		fn, err := L.LoadString(`local o = ...; return o:ping()`)
		if err != nil {
			t.Fatal(err)
		}
		co, _ := L.NewThread()
		for i := 1; i <= 3; i++ {
			co.Push(co.NewFunctionFromProto(fn.Proto))
			co.Push(oVal)
			if err := co.PCall(1, 1, nil); err != nil {
				t.Fatal(err)
			}
			if co.Get(-1) != LNumber(42) {
				t.Fatalf("call %d = %v, want 42", i, co.Get(-1))
			}
			co.Pop(1)
			if co.ic != &emptyFieldIC {
				t.Fatalf("cold coroutine allocated private IC on call %d (want shared emptyFieldIC for first 3 calls)", i)
			}
		}
		// 4th call warms and allocates private IC.
		co.Push(co.NewFunctionFromProto(fn.Proto))
		co.Push(oVal)
		if err := co.PCall(1, 1, nil); err != nil {
			t.Fatal(err)
		}
		co.Pop(1)
		if co.ic == &emptyFieldIC {
			t.Fatalf("expected 4th call to allocate private IC")
		}
	}

	// 2. 32-bit ShapeID overflow guard, strong low-32-bit collision anti-false-positive
	// tests (own field override + permuted metatable slot order on both OP_SELF and
	// OP_GETTABLEKS), and exact 3rd-miss-Proto / 4th-miss-MustBeNil downgrade check.
	{
		L := NewState()
		defer L.Close()
		fn, err := L.LoadString(`
			local M = {}
			M.__index = M
			function M:run() return 100 end
			local o = setmetatable({ x = 1 }, M)
			local function callSelf(t) return t:run() end
			local function callGet(t) return t.run(t) end
			for i = 1, 10 do
				assert(callSelf(o) == 100)
				assert(callGet(o) == 100)
			end
			return callSelf, callGet, o, M
		`)
		if err != nil {
			t.Fatal(err)
		}
		L.Push(fn)
		if err := L.PCall(0, 4, nil); err != nil {
			t.Fatal(err)
		}
		mt := L.Get(-1).(*LTable)
		o := L.Get(-2).(*LTable)
		callGet := L.Get(-3).(*LFunction)
		callSelf := L.Get(-4).(*LFunction)
		L.Pop(4)

		origRecvID := o.record.shapeID
		origMtID := mt.record.shapeID

		// Build a permuted metatable shape ("run" at slot 0, "__index" at slot 1 -- reversed
		// from M where "__index" is slot 0 and "run" is slot 1) with colliding low-32-bit shapeID.
		fnPerm, err := L.LoadString(`
			local MP = { run = function() return 888 end, __index = nil }
			MP.__index = MP
			local own = { x = 1, run = function() return 555 end }
			return MP, own
		`)
		if err != nil {
			t.Fatal(err)
		}
		L.Push(fnPerm)
		if err := L.PCall(0, 2, nil); err != nil {
			t.Fatal(err)
		}
		ownTemplate := L.Get(-1).(*LTable)
		mpTemplate := L.Get(-2).(*LTable)
		L.Pop(2)

		mtHighPerm := L.NewTable()
		mtHighPerm.record = &shapeStorage{
			shape:   mpTemplate.record.shape,
			shapeID: origMtID | (uint64(1) << 32),
			slots:   append([]tvalue(nil), mpTemplate.record.slots...),
		}
		idxP, _ := mtHighPerm.record.shape.lookup("__index", mmHashIndex)
		mtHighPerm.record.slots[idxP] = valTable(mtHighPerm)
		mtHighPerm.hashCount = mpTemplate.hashCount
		mtHighPerm.nomm = mpTemplate.nomm

		// Strong receiver collision: low 32 bits == origRecvID, bit 32 set, HAS OWN `run` = 555!
		// If high 32 bits were truncated, Proto IC would falsely return 100 instead of own 555.
		oHighOwn := L.NewTable()
		oHighOwn.record = &shapeStorage{
			shape:   ownTemplate.record.shape,
			shapeID: origRecvID | (uint64(1) << 32),
			slots:   append([]tvalue(nil), ownTemplate.record.slots...),
		}
		oHighOwn.hashCount = ownTemplate.hashCount
		oHighOwn.Metatable = mt

		// mtSID > 0xffffffff with permuted slot order (and colliding low 32 bits == origMtID).
		oMtPerm := L.NewTable()
		oMtPerm.record = &shapeStorage{
			shape:   o.record.shape,
			shapeID: origRecvID,
			slots:   append([]tvalue(nil), o.record.slots...),
		}
		oMtPerm.hashCount = o.hashCount
		oMtPerm.Metatable = mtHighPerm

		// Both recvSID and mtSID > 0xffffffff with colliding low 32 bits.
		oBothHigh := L.NewTable()
		oBothHigh.record = &shapeStorage{
			shape:   o.record.shape,
			shapeID: origRecvID | (uint64(1) << 32),
			slots:   append([]tvalue(nil), o.record.slots...),
		}
		oBothHigh.hashCount = o.hashCount
		oBothHigh.Metatable = mtHighPerm

		for _, entry := range []struct {
			label string
			fn    *LFunction
		}{
			{"OP_SELF", callSelf},
			{"OP_GETTABLEKS", callGet},
		} {
			for _, tc := range []struct {
				name string
				obj  *LTable
				want LNumber
			}{
				{"recvOwnOverflowCollision", oHighOwn, 555},
				{"mtPermutedOverflowCollision", oMtPerm, 888},
				{"bothOverflowCollision", oBothHigh, 888},
			} {
				L.Push(entry.fn)
				L.Push(tc.obj)
				if err := L.PCall(1, 1, nil); err != nil {
					t.Fatalf("%s/%s err: %v", entry.label, tc.name, err)
				}
				if got := L.Get(-1); got != tc.want {
					t.Fatalf("%s/%s got %v, want %v (32-bit truncation collision!)", entry.label, tc.name, got, tc.want)
				}
				L.Pop(1)
			}
		}

		// Exact 3rd-miss-Proto / 4th-miss-MustBeNil check on a fresh warmed Proto IC.
		L3 := NewState()
		defer L3.Close()
		fn3, err := L3.LoadString(`
			local M = {}
			M.__index = M
			function M:run() return 100 end
			local o = setmetatable({ x = 1 }, M)
			local function f(t) return t:run() end
			for i = 1, 10 do assert(f(o) == 100) end
			return f, o, M
		`)
		if err != nil {
			t.Fatal(err)
		}
		L3.Push(fn3)
		if err := L3.PCall(0, 3, nil); err != nil {
			t.Fatal(err)
		}
		mt3 := L3.Get(-1).(*LTable)
		o3 := L3.Get(-2).(*LTable)
		f3 := L3.Get(-3).(*LFunction)
		L3.Pop(3)
		o3High := L3.NewTable()
		o3High.record = &shapeStorage{
			shape:   o3.record.shape,
			shapeID: o3.record.shapeID | (uint64(1) << 32),
			slots:   append([]tvalue(nil), o3.record.slots...),
		}
		o3High.hashCount = o3.hashCount
		o3High.Metatable = mt3
		findMode := func(protoID uint64) uint32 {
			for i := range L3.ic.entries {
				if L3.ic.entries[i].protoID == protoID {
					return L3.ic.entries[i].data & icModeMask
				}
			}
			return 0xffffffff
		}
		for miss := 1; miss <= 4; miss++ {
			L3.Push(f3)
			L3.Push(o3High)
			if err := L3.PCall(1, 1, nil); err != nil {
				t.Fatal(err)
			}
			if L3.Get(-1) != LNumber(100) {
				t.Fatalf("overflow miss %d got %v, want 100", miss, L3.Get(-1))
			}
			L3.Pop(1)
			mode := findMode(f3.Proto.icID)
			if miss <= 3 && mode != icModeProto {
				t.Fatalf("after overflow miss %d: mode=%x, want icModeProto (%x)", miss, mode, icModeProto)
			}
			if miss == 4 && mode != icModeShape {
				t.Fatalf("after overflow miss 4: mode=%x, want downgraded icModeShape (%x)", mode, icModeShape)
			}
		}
	}

	// 3. High RK (>256 constants) OP_SELF with C == A+1, constant-RK Proto IC across GC,
	// and true cross-key/cross-slot IC bucket collision (verified icIdxF == icIdxG).
	{
		L := NewState()
		defer L.Close()
		var sb strings.Builder
		sb.WriteString(`
			local M = {}
			M.__index = M
			function M:hiMethod(v) return self.x + v end
			local o = setmetatable({ x = 10 }, M)
			local function highSelf()
				local _p
		`)
		for i := 0; i < 270; i++ {
			fmt.Fprintf(&sb, "_p = 'hc_%d'\n", i)
		}
		sb.WriteString(`
				return o:hiMethod(5)
			end
			for i = 1, 10 do
				assert(highSelf() == 15)
			end
			return highSelf
		`)
		fnHigh, err := L.LoadString(sb.String())
		if err != nil {
			t.Fatal(err)
		}
		L.Push(fnHigh)
		if err := L.PCall(0, 1, nil); err != nil {
			t.Fatal(err)
		}
		highSelfFn := L.Get(-1).(*LFunction)
		L.Pop(1)
		foundHighCA1 := false
		for _, inst := range highSelfFn.Proto.Code {
			if opGetOpCode(inst) == OP_SELF {
				a := opGetArgA(inst)
				c := opGetArgC(inst)
				if !opIsK(c) && c == a+1 {
					foundHighCA1 = true
				}
			}
		}
		if !foundHighCA1 {
			t.Fatalf("expected high-RK OP_SELF with C == A+1 in highSelf")
		}

		// Constant-RK Proto IC across GC + method replacement + finalizer check.
		var freed atomic.Int32
		L.SetGlobal("mkGCVal", L.NewFunction(func(L *LState) int {
			p := new([64]byte)
			runtime.SetFinalizer(p, func(*[64]byte) { freed.Add(1) })
			ud := L.NewUserData()
			ud.Value = p
			L.Push(ud)
			return 1
		}))
		fnGC, err := L.LoadString(`
			local M = {}
			M.__index = M
			local sentinel = mkGCVal()
			function M:act() return sentinel and 11 end
			local o = setmetatable({ x = 1 }, M)
			local function callAct(t) return t:act() end
			for i = 1, 10 do assert(callAct(o) == 11) end
			return callAct, o, M
		`)
		if err != nil {
			t.Fatal(err)
		}
		L.Push(fnGC)
		if err := L.PCall(0, 3, nil); err != nil {
			t.Fatal(err)
		}
		mtGC := L.Get(-1).(*LTable)
		oGC := L.Get(-2).(*LTable)
		callActGC := L.Get(-3).(*LFunction)
		L.Pop(3)
		foundProtoGC := false
		for i := range L.ic.entries {
			if L.ic.entries[i].protoID == callActGC.Proto.icID && (L.ic.entries[i].data&icModeMask) == icModeProto {
				foundProtoGC = true
				break
			}
		}
		if !foundProtoGC {
			t.Fatalf("expected constant-RK callAct to install icModeProto before GC")
		}
		// Replace M.act so old closure capturing sentinel becomes unreachable; Proto IC must not pin it.
		mtGC.RawSetString("act", L.NewFunction(func(L *LState) int { L.Push(LNumber(22)); return 1 }))
		for i := 0; i < 20 && freed.Load() == 0; i++ {
			runtime.GC()
			runtime.Gosched()
			time.Sleep(2 * time.Millisecond)
		}
		if freed.Load() == 0 {
			t.Fatalf("Proto IC unexpectedly pinned replaced method closure across GC")
		}
		L.Push(callActGC)
		L.Push(oGC)
		if err := L.PCall(1, 1, nil); err != nil {
			t.Fatal(err)
		}
		if L.Get(-1) != LNumber(22) {
			t.Fatalf("post-GC replaced method returned %v, want 22", L.Get(-1))
		}
		L.Pop(1)

		// True cross-key / cross-slot IC bucket collision: explicitly locate two distinct
		// protos calling different methods (at different slots) that hash to the EXACT SAME icIdx!
		if err := L.DoString(`
			MColl = {}
			MColl.__index = MColl
			function MColl:f() return 1 end
			function MColl:g() return 2 end
			OColl = setmetatable({ x = 1 }, MColl)
		`); err != nil {
			t.Fatal(err)
		}
		mColl := L.GetGlobal("MColl").(*LTable)
		oColl := L.GetGlobal("OColl")
		slotF, okF := mColl.record.shape.lookup("f", hashString("f"))
		slotG, okG := mColl.record.shape.lookup("g", hashString("g"))
		if !okF || !okG || slotF == slotG {
			t.Fatalf("expected distinct method slots for f (%d) and g (%d)", slotF, slotG)
		}
		findSelfICIdx := func(p *FunctionProto) (uint64, bool) {
			for pc, inst := range p.Code {
				if opGetOpCode(inst) == OP_SELF {
					// In mainLoop, pc has already been incremented by 1 before switch.
					return ((p.icID << 4) ^ p.icID ^ uint64(pc+1)) & fieldICMask, true
				}
			}
			return 0, false
		}
		byBucketF := make(map[uint64]*LFunction)
		var collFnF, collFnG *LFunction
		var collBucket uint64
		for i := 0; i < 600 && collFnF == nil; i++ {
			ff, err := L.LoadString(`local o = ...; return o:f()`)
			if err != nil {
				t.Fatal(err)
			}
			if idx, ok := findSelfICIdx(ff.Proto); ok {
				byBucketF[idx] = ff
			}
			// Add one extra statement so OP_SELF PC parity differs from ff, guaranteeing
			// exact icIdx collision between distinct protos calling different methods.
			fg, err := L.LoadString(`local o = ...; local _ = 1; return o:g()`)
			if err != nil {
				t.Fatal(err)
			}
			if idx, ok := findSelfICIdx(fg.Proto); ok {
				if prev, hit := byBucketF[idx]; hit && prev.Proto.icID != fg.Proto.icID {
					collFnF = prev
					collFnG = fg
					collBucket = idx
				}
			}
		}
		if collFnF == nil || collFnG == nil {
			t.Fatalf("failed to find colliding f/g protos sharing an IC bucket")
		}
		_ = collBucket
		for round := 0; round < 50; round++ {
			L.Push(collFnF)
			L.Push(oColl)
			if err := L.PCall(1, 1, nil); err != nil {
				t.Fatal(err)
			}
			if L.Get(-1) != LNumber(1) {
				t.Fatalf("round %d fnF got %v, want 1", round, L.Get(-1))
			}
			L.Pop(1)
			L.Push(collFnG)
			L.Push(oColl)
			if err := L.PCall(1, 1, nil); err != nil {
				t.Fatal(err)
			}
			if L.Get(-1) != LNumber(2) {
				t.Fatalf("round %d fnG got %v, want 2", round, L.Get(-1))
			}
			L.Pop(1)
		}
	}
}

func TestProtoICConcurrentReadOnlyRace(t *testing.T) {
	// Share read-only OOP instances and metatables (both self-index and no-__index)
	// across 12 goroutines under -race to verify pure read-only lookupSelfIndexProtoSlot
	// and icModeProto execution.
	L0 := NewState()
	defer L0.Close()

	if err := L0.DoString(`
		M1 = {}
		M1.__index = M1
		function M1:eval(k) return self.x * k + self.y end

		M2 = {}
		M2.__index = M2
		function M2:eval(k) return self.a + self.b * k end

		MNoIdx = { dummy = 1 }

		O1 = setmetatable({ x = 3, y = 4 }, M1)
		O2 = setmetatable({ a = 5, b = 6 }, M2)
		ONoIdx = setmetatable({ x = 1 }, MNoIdx)
	`); err != nil {
		t.Fatal(err)
	}
	o1 := L0.GetGlobal("O1")
	o2 := L0.GetGlobal("O2")
	oNoIdx := L0.GetGlobal("ONoIdx")

	proto, err := L0.LoadString(`
		local s = 0
		for i = 1, 500 do
			s = s + O1:eval(2) + O2:eval(3)
			if ONoIdx.missing then s = s + 1 end
		end
		return s
	`)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			L := NewState()
			defer L.Close()
			L.SetGlobal("O1", o1)
			L.SetGlobal("O2", o2)
			L.SetGlobal("ONoIdx", oNoIdx)
			for r := 0; r < 5; r++ {
				L.Push(L.NewFunctionFromProto(proto.Proto))
				if err := L.PCall(0, 1, nil); err != nil {
					errs <- err
					return
				}
				if got := L.Get(-1); got != LNumber(16500) {
					errs <- fmt.Errorf("got %v, want 16500", got)
					return
				}
				L.Pop(1)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestProtoICRandomizedDifferential(t *testing.T) {
	// 3,000 randomized OOP cases comparing Shape receivers/metatables against
	// forced-Dictionary receivers/metatables across randomized metatable key/slot
	// insertion order, same-layout different-__index instances, mixed access ratios
	// (1:1, 1:4, 4:1, phase shift), Dict/Proto mixes, hot replacement, deletion,
	// restoration, own override, own-nil, inheritance, and gob roundtrips.
	var seed uint64 = 0x504841534533 // "PHASE3"
	nextRand := func() uint64 {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return seed
	}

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
			if err := gob.NewDecoder(&buf).Decode(&decoded); err != nil {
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

	mtFields := []string{"__index", "m", "p1", "p2", "p3"}
	recvFields := []string{"x", "a", "b", "c"}

	for tc := 0; tc < 3000; tc++ {
		useParent := (nextRand() & 1) == 1
		useOwnNil := (nextRand() & 3) == 0
		useSameLayoutNonSelf := (nextRand() & 3) == 0
		useDictMix := (nextRand() & 3) == 0
		ratioMode := int(nextRand() % 4) // 0=1:1, 1=1:4, 2=4:1, 3=phase-shift
		opOrder := int(nextRand() % 6)
		useGob := (tc % 50) == 0
		nExtra := int(nextRand() % 4)

		mtOrder := make([]string, len(mtFields))
		copy(mtOrder, mtFields)
		for i := len(mtOrder) - 1; i > 0; i-- {
			j := int(nextRand() % uint64(i+1))
			mtOrder[i], mtOrder[j] = mtOrder[j], mtOrder[i]
		}
		rOrder := make([]string, len(recvFields))
		copy(rOrder, recvFields)
		for i := len(rOrder) - 1; i > 0; i-- {
			j := int(nextRand() % uint64(i+1))
			rOrder[i], rOrder[j] = rOrder[j], rOrder[i]
		}

		gen := func(forceDict bool) string {
			var sb strings.Builder
			newTbl := "{}"
			if forceDict {
				newTbl = "{ [false] = true }"
			}
			fmt.Fprintf(&sb, "local P = %s\nP.__index = P\nfunction P:m(a) return (self.x or 0) + a + 100 end\n", newTbl)
			// Build M1 with randomized key insertion order so __index and m occupy varying slots 0..4.
			fmt.Fprintf(&sb, "local M1 = %s\n", newTbl)
			for _, k := range mtOrder {
				switch k {
				case "__index":
					sb.WriteString("M1.__index = M1\n")
				case "m":
					sb.WriteString("function M1:m(a) return (self.x or 0) + a + 10 end\n")
				default:
					fmt.Fprintf(&sb, "M1.%s = 1\n", k)
				}
			}
			if useParent {
				sb.WriteString("setmetatable(M1, P)\n")
			}
			// Build M1Alt with IDENTICAL layout to M1, but non-self __index!
			fmt.Fprintf(&sb, "local M1Alt = %s\n", newTbl)
			for _, k := range mtOrder {
				switch k {
				case "__index":
					sb.WriteString("M1Alt.__index = { m = function(self, a) return (self.x or 0) + a + 55 end }\n")
				case "m":
					sb.WriteString("M1Alt.m = function(self, a) return -999 end\n")
				default:
					fmt.Fprintf(&sb, "M1Alt.%s = 2\n", k)
				}
			}
			fmt.Fprintf(&sb, "local M2 = %s\nM2.__index = M2\nfunction M2:m(a) return (self.y or 0) + a + 20 end\n", newTbl)

			sb.WriteString("local o1 = { ")
			if forceDict {
				sb.WriteString("[false] = true, ")
			}
			for i := 0; i < 1+nExtra && i < len(rOrder); i++ {
				if i > 0 {
					sb.WriteString(", ")
				}
				fmt.Fprintf(&sb, "%s = %d", rOrder[i], i+3)
			}
			if useOwnNil {
				sb.WriteString(", m = nil")
			}
			sb.WriteString(" }\n")
			if forceDict {
				sb.WriteString("local o2 = { [false] = true, y = 7 }\nlocal oAlt = { [false] = true, ")
			} else {
				sb.WriteString("local o2 = { y = 7 }\nlocal oAlt = { ")
			}
			for i := 0; i < 1+nExtra && i < len(rOrder); i++ {
				if i > 0 {
					sb.WriteString(", ")
				}
				fmt.Fprintf(&sb, "%s = %d", rOrder[i], i+5)
			}
			sb.WriteString(" }\n")
			sb.WriteString("local oDict = { [false] = 9, x = 4, m = function(self, a) return 200 + a end }\n")
			sb.WriteString("setmetatable(o1, M1)\nsetmetatable(o2, M2)\nsetmetatable(oAlt, M1Alt)\n")

			sb.WriteString("local out = {}\n")
			sb.WriteString("local function callM(o, a) local fn = o.m; if fn then return o:m(a) else return -1 end end\n")
			sb.WriteString("local second = o2\n")
			if useSameLayoutNonSelf {
				sb.WriteString("second = oAlt\n")
			} else if useDictMix {
				sb.WriteString("second = oDict\n")
			}
			switch ratioMode {
			case 0: // 1:1
				sb.WriteString("for i = 1, 6 do out[#out+1] = tostring(callM(o1, i)); out[#out+1] = tostring(callM(second, i)) end\n")
			case 1: // 1:4
				sb.WriteString("for i = 1, 3 do out[#out+1] = tostring(callM(o1, i)); for j = 1, 4 do out[#out+1] = tostring(callM(second, j)) end end\n")
			case 2: // 4:1
				sb.WriteString("for i = 1, 3 do for j = 1, 4 do out[#out+1] = tostring(callM(o1, j)) end; out[#out+1] = tostring(callM(second, i)) end\n")
			case 3: // phase shift
				sb.WriteString("for i = 1, 5 do out[#out+1] = tostring(callM(second, i)) end\nfor i = 1, 6 do out[#out+1] = tostring(callM(o1, i)) end\n")
			}

			// Execute mutations in randomized order.
			mutDelete := "M1.m = nil\nfor i = 1, 5 do out[#out+1] = tostring(callM(o1, i)) end\nM1.m = function(self, a) return (self.x or 0) + a + 40 end\nout[#out+1] = tostring(callM(o1, 4))\n"
			mutOverride := "o1.m = function(self, a) return 777 + a end\nout[#out+1] = tostring(callM(o1, 5))\no1.m = nil\nout[#out+1] = tostring(callM(o1, 6))\n"
			mutSwapIdx := "M1.__index = function(t, k) return function(_, a) return 888 + a end end\nout[#out+1] = tostring(callM(o1, 7))\nM1.__index = M1\nout[#out+1] = tostring(callM(o1, 8))\n"
			switch opOrder {
			case 0:
				sb.WriteString(mutDelete + mutOverride + mutSwapIdx)
			case 1:
				sb.WriteString(mutOverride + mutSwapIdx + mutDelete)
			case 2:
				sb.WriteString(mutSwapIdx + mutDelete + mutOverride)
			case 3:
				sb.WriteString(mutDelete + mutSwapIdx)
			case 4:
				sb.WriteString(mutOverride + mutDelete)
			case 5:
				sb.WriteString("M1.m = function(self, a) return (self.x or 0) + a + 30 end\nout[#out+1] = tostring(callM(o1, 2))\n" + mutSwapIdx)
			}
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
			t.Fatalf("case %d mismatch:\nshape=%s\ndict =%s\nsrc:\n%s", tc, shapeOut, dictOut, gen(false))
		}
	}
}
