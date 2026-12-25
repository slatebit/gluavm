package lua

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"unsafe"
)

type customExternalValue struct {
	id int
}

func (c *customExternalValue) String() string   { return "custom" }
func (c *customExternalValue) Type() LValueType { return LTUserData }

type customStringExternalValue struct {
	s string
}

func (c customStringExternalValue) String() string   { return c.s }
func (c customStringExternalValue) Type() LValueType { return LTString }

type mutableExternalValue struct {
	label string
}

func (m *mutableExternalValue) String() string   { return m.label }
func (m *mutableExternalValue) Type() LValueType { return LTUserData }

type customType9Value struct {
	id int
}

func (c *customType9Value) String() string   { return fmt.Sprintf("type9:%d", c.id) }
func (c *customType9Value) Type() LValueType { return LValueType(9) }

type wrappedTableValue struct {
	*LTable
}

type reentrantExternalValue struct {
	L  *LState
	id int
}

func (x *reentrantExternalValue) String() string { return "reentrant" }
func (x *reentrantExternalValue) Type() LValueType {
	n := x.L.GetTop()
	x.L.SetTop(600)
	x.L.SetTop(n)
	return LTUserData
}

type nanExternalValue struct {
	v float64
}

func (x nanExternalValue) String() string   { return "nanext" }
func (x nanExternalValue) Type() LValueType { return LTUserData }

func TestTValueSizeAndBasicTypes(t *testing.T) {
	wantSize := unsafe.Sizeof(unsafe.Pointer(nil)) + unsafe.Sizeof(uint64(0))
	if got := unsafe.Sizeof(tvalue{}); got != wantSize {
		t.Fatalf("expected sizeof(tvalue) == %d, got %d", wantSize, got)
	}

	// Nil / Bool / Number / String / Empty string
	if !valNil.isNil() || valNil.asBool() || valNil.Type() != LTNil {
		t.Fatalf("invalid valNil")
	}
	if valFalse.asBool() || !valFalse.isFalse() || valFalse.Type() != LTBool {
		t.Fatalf("invalid valFalse")
	}
	if !valTrue.asBool() || valTrue.isFalse() || valTrue.Type() != LTBool {
		t.Fatalf("invalid valTrue")
	}
	es := valString("")
	if !es.isString() || es.ptr == nil || es.str() != "" || es.Type() != LTString {
		t.Fatalf("invalid empty string value: %+v", es)
	}
	if valToLValue(es) != LString("") {
		t.Fatalf("empty string round-trip mismatch")
	}
	if !valRawEqual(es, valString("")) {
		t.Fatalf("empty strings should be raw equal")
	}

	// -0.0 and +0.0 equivalence
	pz := valNumber(0)
	nz := valNumber(LNumber(math.Copysign(0, -1)))
	if !valRawEqual(pz, nz) {
		t.Fatalf("-0.0 and +0.0 must be raw equal")
	}
	if hashValue(pz) != hashValue(nz) {
		t.Fatalf("-0.0 and +0.0 must have identical hash")
	}
	tb := newLTable(0, 4)
	tb.rawSetV(nz, valNumber(42))
	if got := tb.rawGetV(pz); !got.isNumber() || got.number() != 42 {
		t.Fatalf("expected table[+0.0] == 42 after setting table[-0.0], got %+v", got)
	}

	// Adversarial NaN payloads near/above tagNil must normalize safely and survive unary minus.
	for _, bits := range []uint64{
		0x7ff9_0000_0000_0000,
		0xfff9_0000_0000_0000,
		0xfff9_0000_0000_0001,
		0xfff9_0000_0000_0002,
		0xfffa_0000_0000_0005,
		0xffff_ffff_ffff_ffff,
	} {
		nan := LNumber(math.Float64frombits(bits))
		v := valFromLValue(nan)
		if !v.isNumber() || v.isNil() || !math.IsNaN(float64(v.number())) {
			t.Fatalf("NaN payload 0x%x failed normalization: %+v", bits, v)
		}
		neg := valNumber(-v.number())
		if !neg.isNumber() || neg.isNil() || !math.IsNaN(float64(neg.number())) {
			t.Fatalf("negated NaN payload 0x%x spoofed tag: %+v", bits, neg)
		}
	}

	// Nil LChannel and custom external LValue round-trip.
	var nilCh LChannel
	vc := valFromLValue(nilCh)
	if !vc.isChannel() || vc.Type() != LTChannel || vc.channel() != nil {
		t.Fatalf("nil LChannel round-trip failed: %+v", vc)
	}
	if !valRawEqual(vc, valFromLValue(nilCh)) {
		t.Fatalf("two nil LChannels should be equal")
	}
	ext1 := &customExternalValue{id: 1}
	ext2 := &customExternalValue{id: 2}
	ve1 := valFromLValue(ext1)
	if valToLValue(ve1) != ext1 {
		t.Fatalf("external LValue round-trip failed")
	}
	if !valRawEqual(ve1, valFromLValue(ext1)) || valRawEqual(ve1, valFromLValue(ext2)) {
		t.Fatalf("external LValue equality failed")
	}
}

func TestUnboxedGoAPIs(t *testing.T) {
	L := NewState()
	defer L.Close()

	L.PushNumber(3.5)
	L.PushString("hello")
	L.PushBool(true)
	L.PushBool(false)
	L.PushNil()
	L.PushNumber(LNumber(math.Float64frombits(0xfff9_0000_0000_0000)))

	if n, ok := L.GetNumber(1); !ok || n != 3.5 {
		t.Fatalf("GetNumber(1) = %v, %v", n, ok)
	}
	if _, ok := L.GetString(1); ok {
		t.Fatalf("GetString(1) should fail on number")
	}
	if s, ok := L.GetString(2); !ok || s != "hello" {
		t.Fatalf("GetString(2) = %q, %v", s, ok)
	}
	if b, ok := L.GetBool(3); !ok || !b {
		t.Fatalf("GetBool(3) = %v, %v", b, ok)
	}
	if b, ok := L.GetBool(4); !ok || b {
		t.Fatalf("GetBool(4) = %v, %v", b, ok)
	}
	if _, ok := L.GetBool(5); ok {
		t.Fatalf("GetBool(5) should fail on nil")
	}
	if L.GetType(1) != LTNumber || L.GetType(2) != LTString || L.GetType(3) != LTBool || L.GetType(5) != LTNil {
		t.Fatalf("GetType mismatch")
	}
	if n, ok := L.GetNumber(6); !ok || !math.IsNaN(float64(n)) || L.GetType(6) != LTNumber {
		t.Fatalf("PushNumber NaN normalization failed: %v %v %v", n, ok, L.GetType(6))
	}

	// Verify zero-alloc Go<->Lua callback using unboxed APIs.
	L.SetGlobal("add2", L.NewFunction(func(L *LState) int {
		a, ok1 := L.GetNumber(1)
		b, ok2 := L.GetNumber(2)
		if !ok1 || !ok2 {
			L.RaiseError("expected numbers")
		}
		L.PushNumber(a + b)
		return 1
	}))
	if err := L.DoString(`assert(add2(10.5, 20.25) == 30.75)`); err != nil {
		t.Fatal(err)
	}
}

func TestExternalValueSemantics(t *testing.T) {
	{
		L := NewState()
		defer L.Close()
		// equalsV with custom external LValue (userdata-typed & string-typed).
		ext1 := &customExternalValue{id: 1}
		ext2 := &customExternalValue{id: 2}
		if !L.RawEqual(ext1, ext1) || !L.Equal(ext1, ext1) {
			t.Fatalf("expected external LValue to equal itself")
		}
		if L.RawEqual(ext1, ext2) || L.Equal(ext1, ext2) {
			t.Fatalf("expected distinct external LValues to be unequal")
		}
		sext1 := customStringExternalValue{s: "alpha"}
		sext2 := customStringExternalValue{s: "beta"}
		if !L.RawEqual(sext1, sext1) || !L.Equal(sext1, sext1) {
			t.Fatalf("expected string-typed external LValue to equal itself")
		}
		if L.RawEqual(sext1, sext2) || L.Equal(sext1, sext2) {
			t.Fatalf("expected distinct string-typed external LValues to be unequal")
		}
	}

	// Float with bit pattern 0x0900000000000000 (== tagExternal) must not panic in RawEqual/Equal.
	{
		L := NewState()
		x := LNumber(math.Float64frombits(0x0900000000000000))
		if !L.RawEqual(x, x) || !L.Equal(x, x) {
			L.Close()
			t.Fatalf("expected float 0x0900000000000000 to equal itself")
		}
		L.Close()
	}

	// Mutable custom external LValue pointer key must have stable hash.
	{
		L := NewState()
		tbl := L.NewTable()
		k := &mutableExternalValue{label: "before"}
		tbl.RawSet(k, LNumber(1))
		k.label = "after"
		if got := tbl.RawGet(k); got != LNumber(1) {
			L.Close()
			t.Fatalf("lost key after mutation: got %v", got)
		}
		tbl.RawSet(k, LNumber(2))
		count := 0
		tbl.ForEach(func(key, val LValue) {
			count++
		})
		if count != 1 || tbl.RawGet(k) != LNumber(2) {
			L.Close()
			t.Fatalf("expected 1 key with value 2, got count=%d val=%v", count, tbl.RawGet(k))
		}
		L.Close()
	}

	// Custom LTUserData external LValue vs native *LUserData with shared __eq metatable.
	{
		L := NewState()
		mt := L.NewTable()
		mt.RawSetString("__eq", L.NewFunction(func(L *LState) int {
			L.Push(LTrue)
			return 1
		}))
		ext := &customExternalValue{id: 1}
		L.SetMetatable(ext, mt)
		ud := L.NewUserData()
		L.SetMetatable(ud, mt)
		if !L.Equal(ext, ud) || !L.Equal(ud, ext) {
			L.Close()
			t.Fatalf("expected Go L.Equal(ext, ud) == true")
		}
		L.SetGlobal("ext", ext)
		L.SetGlobal("ud", ud)
		if err := L.DoString(`
			assert(ext == ud, "expected ext == ud")
			assert(ud == ext, "expected ud == ext")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Go API: Custom LValueType >= 9 must not panic in SetMetatable / GetMetatable.
	{
		L := NewState()
		v := &customType9Value{id: 7}
		mt := L.NewTable()
		mt.RawSetString("tag", LString("ok"))
		L.SetMetatable(v, mt)
		got := L.GetMetatable(v)
		if got != mt {
			L.Close()
			t.Fatalf("expected custom LValueType metatable to round-trip, got %v", got)
		}
		L.Close()
	}

	// RegisterModule must not panic when package.loaded contains a custom LTTable wrapper.
	{
		L := NewState()
		w := &wrappedTableValue{L.NewTable()}
		L.SetGlobal("w", w)
		if err := L.DoString(`package.loaded.hook = w`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		got := L.RegisterModule("hook", nil)
		if got != w {
			L.Close()
			t.Fatalf("expected wrapped table back, got %T", got)
		}
		L.Close()
	}

	// New #4 (P2): Custom LValue.Type() re-entering VM and resizing registry must not corrupt ffType or OP_EQ.
	{
		L := NewState(Options{RegistrySize: 128, RegistryMaxSize: 2000})
		L.SetGlobal("x", &reentrantExternalValue{L: L, id: 1})
		L.SetGlobal("y", &reentrantExternalValue{L: L, id: 2})
		if err := L.DoString(`local a = type(x); assert(a == "userdata", "got " .. tostring(a))`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()

		L2 := NewState(Options{RegistrySize: 128, RegistryMaxSize: 2000})
		L2.SetGlobal("x", &reentrantExternalValue{L: L2, id: 1})
		L2.SetGlobal("y", &reentrantExternalValue{L: L2, id: 2})
		if err := L2.DoString(`local a = (x == y); assert(a == false, "expected false, got " .. tostring(a))`); err != nil {
			L2.Close()
			t.Fatal(err)
		}
		L2.Close()
	}

	// New #5 (P2): tvalue returned by Upvalue.valueV() passed back via LValue APIs preserves native semantics.
	{
		L := NewState()
		uFalse := L.NewClosure(func(*LState) int { return 0 }, LFalse).Upvalues[0]
		uNil := L.NewClosure(func(*LState) int { return 0 }, LNil).Upvalues[0]
		uNum := L.NewClosure(func(*LState) int { return 0 }, LNumber(42)).Upvalues[0]
		uStr := L.NewClosure(func(*LState) int { return 0 }, LString("abc")).Upvalues[0]
		tb := L.NewTable()
		uTab := L.NewClosure(func(*LState) int { return 0 }, tb).Upvalues[0]

		L.SetGlobal("xf", uFalse.valueV())
		L.SetGlobal("xn", uNil.valueV())
		L.SetGlobal("xnum", uNum.valueV())
		L.SetGlobal("xstr", uStr.valueV())
		L.SetGlobal("xtab", uTab.valueV())
		L.SetGlobal("realtab", tb)
		if err := L.DoString(`
			assert(type(xf) == "boolean" and not xf and xf == false)
			assert(type(xn) == "nil" and not xn and xn == nil)
			assert(type(xnum) == "number" and xnum == 42)
			assert(type(xstr) == "string" and xstr == "abc")
			assert(type(xtab) == "table" and xtab == realtab)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// New #9 (P3): Custom external LValue containing NaN must behave consistently across ==, rawequal, and table indexing.
	{
		L := NewState()
		L.SetGlobal("x", nanExternalValue{v: math.NaN()})
		if err := L.DoString(`
			local t = {[x] = 42}
			local function slowRawEq() return rawequal(x, x) end
			assert((x == x) == false, "x==x should be false")
			assert(rawequal(x, x) == false, "fast rawequal should be false")
			assert(slowRawEq() == false, "slow rawequal should be false")
			assert(t[x] == nil, "t[x] should be nil")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// LState.RawSet must reject valNil, NaN tvalue, (*tvalue)(nil), (*LTable)(nil), and nil.
	{
		L := NewState()
		tb := L.NewTable()
		badKeys := []LValue{
			nil,
			LNil,
			valNil,
			valNumberSafe(LNumber(math.NaN())),
			(*tvalue)(nil),
			(*LTable)(nil),
		}
		for i, k := range badKeys {
			panicked := false
			func() {
				defer func() {
					if recover() != nil {
						panicked = true
					}
				}()
				L.RawSet(tb, k, LNumber(1))
			}()
			if !panicked {
				L.Close()
				t.Fatalf("bad key #%d (%T) bypassed L.RawSet validation", i, k)
			}
		}
		if tb.hashCount != 0 {
			L.Close()
			t.Fatalf("expected tb.hashCount == 0, got %d", tb.hashCount)
		}
		L.Close()
	}

	// Abnormal scalar tvalue bits (> tagTrue) must be consistent across Type/String/valToLValue.
	{
		v := tvalue{bits: 0xfff9_0000_0000_0005}
		if v.Type() != LTNil || v.String() != "nil" || valToLValue(v) != LNil {
			t.Fatalf("inconsistent abnormal scalar tvalue: Type=%v String=%q LValue=%v", v.Type(), v.String(), valToLValue(v))
		}
	}

	// Native LString compared with custom external LTString via <, <=, and L.LessThan
	// must raise a comparison error when no metamethod is set, and honor shared __lt/__le
	// metamethods symmetrically when set, without ever reinterpreting externalBox as a string.
	{
		L := NewState()
		extStr := customStringExternalValue{s: "z"}
		L.SetGlobal("extstr", extStr)
		if err := L.DoString(`
			local ok1, e1 = pcall(function() return "a" < extstr end)
			assert(not ok1 and string.find(tostring(e1), "attempt to compare"), tostring(e1))
			local ok2, e2 = pcall(function() return extstr < "a" end)
			assert(not ok2 and string.find(tostring(e2), "attempt to compare"), tostring(e2))
			local ok3, e3 = pcall(function() return "a" <= extstr end)
			assert(not ok3 and string.find(tostring(e3), "attempt to compare"), tostring(e3))
			local ok4, e4 = pcall(function() return extstr <= "a" end)
			assert(not ok4 and string.find(tostring(e4), "attempt to compare"), tostring(e4))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		var caughtErr *ApiError
		func() {
			defer func() {
				if r := recover(); r != nil {
					if ae, ok := r.(*ApiError); ok {
						caughtErr = ae
					} else {
						t.Fatalf("expected *ApiError panic, got %T: %v", r, r)
					}
				}
			}()
			_ = L.LessThan(LString("a"), extStr)
		}()
		if caughtErr == nil || !strings.Contains(caughtErr.Error(), "attempt to compare") {
			L.Close()
			t.Fatalf("expected comparison *ApiError from L.LessThan, got %v", caughtErr)
		}

		// With a shared __lt / __le metatable on LTString, comparisons work symmetrically.
		mt := L.GetMetatable(LString("a")).(*LTable)
		mt.RawSetString("__lt", L.NewFunction(func(ls *LState) int {
			ls.PushBool(ls.Get(1).String() < ls.Get(2).String())
			return 1
		}))
		mt.RawSetString("__le", L.NewFunction(func(ls *LState) int {
			ls.PushBool(ls.Get(1).String() <= ls.Get(2).String())
			return 1
		}))
		if err := L.DoString(`
			assert(("a" < extstr) == true)
			assert((extstr < "a") == false)
			assert(("a" <= extstr) == true)
			assert((extstr <= "z") == true)
			assert((extstr <= "a") == false)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		if !L.LessThan(LString("a"), extStr) || L.LessThan(extStr, LString("a")) {
			L.Close()
			t.Fatalf("expected L.LessThan to honor shared __lt symmetrically")
		}

		// Custom LValueType >= 9 error formatting must not panic with index out of range.
		L.SetGlobal("t9", &customType9Value{id: 1})
		if err := L.DoString(`
			local ok, e = pcall(function() return t9 < 1 end)
			assert(not ok and string.find(tostring(e), "attempt to compare"), tostring(e))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}
}
