package lua

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"
)

type tableModelKey struct {
	kind LValueType
	num  float64
	str  string
	b    bool
	ptr  any
}

func makeModelKey(v LValue) (tableModelKey, bool) {
	switch x := v.(type) {
	case *LNilType:
		return tableModelKey{}, false
	case LNumber:
		f := float64(x)
		if math.IsNaN(f) {
			return tableModelKey{}, false
		}
		if f == 0 {
			f = 0 // Normalize -0.0 to +0.0 per Lua semantics.
		}
		return tableModelKey{kind: LTNumber, num: f}, true
	case LString:
		return tableModelKey{kind: LTString, str: string(x)}, true
	case LBool:
		return tableModelKey{kind: LTBool, b: bool(x)}, true
	case *LTable:
		return tableModelKey{kind: LTTable, ptr: x}, true
	case *LUserData:
		return tableModelKey{kind: LTUserData, ptr: x}, true
	default:
		return tableModelKey{kind: v.Type(), ptr: v}, true
	}
}

type tableModel struct {
	entries map[tableModelKey]LValue
}

func newTableModel() *tableModel {
	return &tableModel{entries: make(map[tableModelKey]LValue)}
}

func (m *tableModel) get(k LValue) LValue {
	mk, ok := makeModelKey(k)
	if !ok {
		return LNil
	}
	if v, exists := m.entries[mk]; exists {
		return v
	}
	return LNil
}

func (m *tableModel) set(k, v LValue) {
	mk, ok := makeModelKey(k)
	if !ok {
		return
	}
	if v == LNil {
		delete(m.entries, mk)
	} else {
		m.entries[mk] = v
	}
}

func propValEqual(L *LState, got, want LValue) bool {
	if gn, okG := got.(LNumber); okG {
		if wn, okW := want.(LNumber); okW {
			gf, wf := float64(gn), float64(wn)
			if math.IsNaN(gf) && math.IsNaN(wf) {
				return true
			}
			return math.Float64bits(gf) == math.Float64bits(wf)
		}
		return false
	}
	return L.RawEqual(got, want)
}

func (m *tableModel) checkExact(t testing.TB, L *LState, tb *LTable, universe []LValue, step string) {
	t.Helper()

	// 1. Check point lookups across the key universe.
	for _, k := range universe {
		want := m.get(k)
		got := tb.RawGet(k)
		if !propValEqual(L, got, want) {
			t.Fatalf("%s: RawGet(%v) = %v, want %v", step, k, got, want)
		}
		gotH := tb.RawGetH(k)
		if !propValEqual(L, gotH, want) {
			t.Fatalf("%s: RawGetH(%v) = %v, want %v", step, k, gotH, want)
		}
		if s, ok := k.(LString); ok {
			gotS := tb.RawGetString(string(s))
			if !propValEqual(L, gotS, want) {
				t.Fatalf("%s: RawGetString(%q) = %v, want %v", step, string(s), gotS, want)
			}
		}
		if n, ok := k.(LNumber); ok && isInteger(n) {
			iv := int(n)
			if LNumber(iv) == n {
				gotI := tb.RawGetInt(iv)
				if !propValEqual(L, gotI, want) {
					t.Fatalf("%s: RawGetInt(%d) = %v, want %v", step, iv, gotI, want)
				}
			}
		}
	}

	// 2. Check border property of tb.Len().
	n := tb.Len()
	if n < 0 {
		t.Fatalf("%s: Len() = %d < 0", step, n)
	}
	if n > 0 {
		if m.get(LNumber(n)) == LNil {
			t.Fatalf("%s: Len() = %d but t[%d] is nil", step, n, n)
		}
		if m.get(LNumber(n+1)) != LNil {
			t.Fatalf("%s: Len() = %d but t[%d] is non-nil (%v)", step, n, n+1, m.get(LNumber(n+1)))
		}
	} else if m.get(LNumber(1)) != LNil {
		t.Fatalf("%s: Len() = 0 but t[1] is non-nil (%v)", step, m.get(LNumber(1)))
	}

	// 3. Check Go Next() traversal visits every live key exactly once.
	seenNext := make(map[tableModelKey]bool, len(m.entries))
	k := LNil
	for guard := 0; guard <= len(m.entries)+4; guard++ {
		nk, nv := L.Next(tb, k)
		if nk == LNil {
			break
		}
		mk, ok := makeModelKey(nk)
		if !ok {
			t.Fatalf("%s: Next yielded invalid key %v", step, nk)
		}
		if seenNext[mk] {
			t.Fatalf("%s: Next yielded duplicate key %v", step, nk)
		}
		seenNext[mk] = true
		want := m.get(nk)
		if want == LNil || !propValEqual(L, nv, want) {
			t.Fatalf("%s: Next(%v) = (%v, %v), want %v", step, k, nk, nv, want)
		}
		k = nk
	}
	if len(seenNext) != len(m.entries) {
		t.Fatalf("%s: Next visited %d keys, want %d", step, len(seenNext), len(m.entries))
	}

	// 4. Check ForEach visits every live key exactly once.
	seenFE := make(map[tableModelKey]bool, len(m.entries))
	tb.ForEach(func(fk, fv LValue) {
		mk, ok := makeModelKey(fk)
		if !ok {
			t.Fatalf("%s: ForEach yielded invalid key %v", step, fk)
		}
		if seenFE[mk] {
			t.Fatalf("%s: ForEach yielded duplicate key %v", step, fk)
		}
		seenFE[mk] = true
		want := m.get(fk)
		if want == LNil || !propValEqual(L, fv, want) {
			t.Fatalf("%s: ForEach yielded (%v, %v), want %v", step, fk, fv, want)
		}
	})
	if len(seenFE) != len(m.entries) {
		t.Fatalf("%s: ForEach visited %d keys, want %d", step, len(seenFE), len(m.entries))
	}
}

func makeKeyUniverse(L *LState) []LValue {
	keys := make([]LValue, 0, 80)
	// Dense ints crossing defaultArrayCap (32), zero, negative, and sparse ints.
	for i := -2; i <= 42; i++ {
		keys = append(keys, LNumber(i))
	}
	keys = append(keys,
		LNumber(50), LNumber(64), LNumber(100), LNumber(1024),
		LNumber(1.5), LNumber(-2.5), LNumber(math.Copysign(0, -1)),
		LString(""), LString("a"), LString("b"), LString("c"), LString("d"),
		LString("k1"), LString("k2"), LString("k3"), LString("k4"),
		LString("k5"), LString("k6"), LString("k7"), LString("k8"),
		LTrue, LFalse,
		L.NewTable(), L.NewTable(), L.NewUserData(), L.NewUserData(),
	)
	return keys
}

func runTableOpWithGen(t testing.TB, L *LState, tb *LTable, model *tableModel, universe []LValue, op byte, keyIdx int, valSeq int, genVal func(int) LValue) {
	key := universe[keyIdx%len(universe)]
	val := genVal(valSeq)

	switch op % 12 {
	case 0, 1: // RawSet
		tb.RawSet(key, val)
		model.set(key, val)
	case 2: // RawSet nil (delete)
		tb.RawSet(key, LNil)
		model.set(key, LNil)
	case 3: // RawSetH non-nil or nil
		if valSeq%3 == 0 {
			tb.RawSetH(key, LNil)
			model.set(key, LNil)
		} else {
			tb.RawSetH(key, val)
			model.set(key, val)
		}
	case 4: // RawSetInt
		iv := (keyIdx % 48) - 2
		if valSeq%4 == 0 {
			tb.RawSetInt(iv, LNil)
			model.set(LNumber(iv), LNil)
		} else {
			tb.RawSetInt(iv, val)
			model.set(LNumber(iv), val)
		}
	case 5: // RawSetString
		sk := fmt.Sprintf("k%d", (keyIdx%8)+1)
		if valSeq%3 == 0 {
			tb.RawSetString(sk, LNil)
			model.set(LString(sk), LNil)
		} else {
			tb.RawSetString(sk, val)
			model.set(LString(sk), val)
		}
	case 6: // Append
		n := tb.Len()
		tb.Append(val)
		if val != LNil {
			model.set(LNumber(n+1), val)
		}
	case 7: // Insert
		n := tb.Len()
		pos := 1
		if n > 0 {
			pos = (keyIdx % (n + 2))
		}
		tb.Insert(pos, val)
		if pos > n || pos <= 0 {
			model.set(LNumber(pos), val)
		} else {
			for p := n; p >= pos; p-- {
				model.set(LNumber(p+1), model.get(LNumber(p)))
			}
			model.set(LNumber(pos), val)
		}
	case 8: // Remove
		n := tb.Len()
		pos := 0
		if n > 0 {
			pos = keyIdx % (n + 2)
		}
		got := tb.Remove(pos)
		var want LValue = LNil
		if n > 0 && pos <= n {
			if pos <= 0 || pos == n {
				want = model.get(LNumber(n))
				model.set(LNumber(n), LNil)
			} else {
				want = model.get(LNumber(pos))
				for p := pos; p < n; p++ {
					model.set(LNumber(p), model.get(LNumber(p+1)))
				}
				model.set(LNumber(n), LNil)
			}
		}
		if t != nil && L != nil && !propValEqual(L, got, want) {
			t.Fatalf("Remove(%d) returned %v, want %v", pos, got, want)
		}
	case 9: // Delete all string keys to exercise hash deletion transitions
		for _, k := range universe {
			if _, ok := k.(LString); ok {
				tb.RawSet(k, LNil)
				model.set(k, LNil)
			}
		}
	case 10: // Delete all non-string hash keys to exercise hash clear transitions
		for _, k := range universe {
			if _, isStr := k.(LString); !isStr {
				if n, isNum := k.(LNumber); !isNum || !isInteger(n) || n < 1 || n > 42 {
					tb.RawSet(k, LNil)
					model.set(k, LNil)
				}
			}
		}
	case 11: // Populate dense 1..36 to exercise sparse->array migrations using phase generator
		for i := 1; i <= 36; i++ {
			v := genVal(valSeq + i)
			if v == LNil {
				v = genVal(valSeq + i + 1)
			}
			tb.RawSetInt(i, v)
			model.set(LNumber(i), v)
		}
	}
}

func runTableOp(tb *LTable, model *tableModel, universe []LValue, op byte, keyIdx int, valSeq int) {
	runTableOpWithGen(nil, nil, tb, model, universe, op, keyIdx, valSeq, func(seq int) LValue {
		return LNumber(seq)
	})
}

// verifyPairsWithInLoopMutation executes a Lua pairs() loop that mutates existing
// keys (updating values, deleting current keys, or tail-removing array elements)
// and asserts zero duplicates and no missed surviving keys.
func verifyPairsWithInLoopMutation(t testing.TB, L *LState, tb *LTable, model *tableModel, mode int, step string) {
	verifyPairsWithInLoopMutationGen(t, L, tb, model, mode, step, func(seq int) LValue {
		return LNumber(900000 + seq)
	})
}

func verifyPairsWithInLoopMutationGen(t testing.TB, L *LState, tb *LTable, model *tableModel, mode int, step string, genVal func(int) LValue) {
	t.Helper()

	initial := make(map[tableModelKey]LValue, len(model.entries))
	for k, v := range model.entries {
		initial[k] = v
	}
	deleted := make(map[tableModelKey]bool)
	seen := make(map[tableModelKey]bool, len(initial))

	L.SetGlobal("__prop_tbl", tb)
	L.SetGlobal("__prop_visit", L.NewFunction(func(ls *LState) int {
		k := ls.Get(1)
		v := ls.Get(2)
		mk, ok := makeModelKey(k)
		if !ok {
			t.Fatalf("%s (mode=%d): pairs yielded invalid key %v", step, mode, k)
		}
		if seen[mk] {
			t.Fatalf("%s (mode=%d): pairs yielded duplicate key %v", step, mode, k)
		}
		if deleted[mk] {
			t.Fatalf("%s (mode=%d): pairs yielded already-deleted key %v", step, mode, k)
		}
		want := model.get(k)
		if want == LNil || !propValEqual(ls, v, want) {
			t.Fatalf("%s (mode=%d): pairs yielded (%v, %v), want %v", step, mode, k, v, want)
		}
		seen[mk] = true

		switch mode {
		case 0:
			// Update existing value in place (no new keys) using phase value generator.
			nv := genVal(len(seen))
			if nv == LNil {
				tb.RawSet(k, LNil)
				model.set(k, LNil)
				deleted[mk] = true
			} else {
				tb.RawSet(k, nv)
				model.set(k, nv)
			}
		case 1:
			// Delete current key during iteration.
			tb.RawSet(k, LNil)
			model.set(k, LNil)
			deleted[mk] = true
		case 2:
			// Delete current key if it's a string or every second key.
			if _, isStr := k.(LString); isStr || len(seen)%2 == 0 {
				tb.RawSet(k, LNil)
				model.set(k, LNil)
				deleted[mk] = true
			}
		case 3:
			// Tail table.remove once or twice when visiting the last array element.
			if n := tb.Len(); n > 0 && k == LNumber(n) {
				tb.Remove(n)
				model.set(LNumber(n), LNil)
				deleted[mk] = true
				if n2 := tb.Len(); n2 > 0 {
					mk2, _ := makeModelKey(LNumber(n2))
					tb.Remove(n2)
					model.set(LNumber(n2), LNil)
					deleted[mk2] = true
				}
			}
		}
		return 0
	}))

	if err := L.DoString(`
		for k, v in pairs(__prop_tbl) do
			__prop_visit(k, v)
		end
	`); err != nil {
		t.Fatalf("%s (mode=%d): pairs loop failed: %v", step, mode, err)
	}

	// Every key that existed at loop start and was never deleted must have been visited.
	for mk := range initial {
		if !deleted[mk] && !seen[mk] {
			t.Fatalf("%s (mode=%d): pairs missed surviving key %+v (visited=%d, initial=%d, deleted=%d)",
				step, mode, mk, len(seen), len(initial), len(deleted))
		}
	}
}

func TestPropertyTableModelAndIteration(t *testing.T) {
	origMax := MaxArrayIndex
	defer func() { MaxArrayIndex = origMax }()

	for _, maxArr := range []int{origMax, 16, 4} {
		MaxArrayIndex = maxArr
		L := NewState()
		universe := makeKeyUniverse(L)
		tb := L.NewTable()
		model := newTableModel()
		rng := rand.New(rand.NewSource(int64(20261225 + maxArr)))

		const totalOps = 4000
		for i := 1; i <= totalOps; i++ {
			op := byte(rng.Intn(12))
			keyIdx := rng.Intn(len(universe))
			runTableOp(tb, model, universe, op, keyIdx, i)

			if i%40 == 0 {
				model.checkExact(t, L, tb, universe, fmt.Sprintf("maxArr=%d step=%d", maxArr, i))
			}
			if i%200 == 0 {
				mode := (i / 200) % 4
				verifyPairsWithInLoopMutation(t, L, tb, model, mode, fmt.Sprintf("maxArr=%d step=%d", maxArr, i))
				model.checkExact(t, L, tb, universe, fmt.Sprintf("maxArr=%d post-iter step=%d", maxArr, i))
			}
		}
		model.checkExact(t, L, tb, universe, fmt.Sprintf("maxArr=%d final", maxArr))
		L.Close()
	}

	// Also run the property test starting from a Shape-backed record table
	// (with >8 fields exercising slotMap, initial nil slots exercising everLive,
	// empty string key, and mixed array + dictionary degradation).
	for _, maxArr := range []int{origMax, 16, 4} {
		MaxArrayIndex = maxArr
		L := NewState()
		universe := makeKeyUniverse(L)
		if err := L.DoString(`
			__shape_prop_tbl = {
				[""] = 1, a = 2, b = nil, c = 3,
				k1 = 4, k2 = nil, k3 = 5, k4 = 6,
				k5 = 7, k6 = 8, k7 = 9, k8 = 10,
			}
		`); err != nil {
			t.Fatal(err)
		}
		tb := L.GetGlobal("__shape_prop_tbl").(*LTable)
		if tb.record == nil {
			t.Fatalf("expected __shape_prop_tbl to start in Shape mode")
		}
		model := newTableModel()
		for k, v := range map[string]LNumber{
			"": 1, "a": 2, "c": 3,
			"k1": 4, "k3": 5, "k4": 6, "k5": 7, "k6": 8, "k7": 9, "k8": 10,
		} {
			model.set(LString(k), v)
		}
		rng := rand.New(rand.NewSource(int64(20261226 + maxArr)))

		// Phase A (400 steps): stay strictly in Shape + dense array hybrid mode
		// (only existing Shape string keys and bounded array indices) and assert
		// tb.record != nil throughout.
		shapeKeys := []LValue{
			LString(""), LString("a"), LString("b"), LString("c"),
			LString("k1"), LString("k2"), LString("k3"), LString("k4"),
			LString("k5"), LString("k6"), LString("k7"), LString("k8"),
		}
		for i := 1; i <= 400; i++ {
			op := byte(rng.Intn(12))
			switch op % 4 {
			case 0: // RawSet non-nil on existing shape key
				k := shapeKeys[rng.Intn(len(shapeKeys))]
				v := LNumber(i)
				tb.RawSet(k, v)
				model.set(k, v)
			case 1: // RawSet nil (delete) on existing shape key
				k := shapeKeys[rng.Intn(len(shapeKeys))]
				tb.RawSet(k, LNil)
				model.set(k, LNil)
			case 2: // Dense array write/append within maxArr
				arrLimit := 4
				if maxArr <= arrLimit {
					arrLimit = maxArr - 1
				}
				if arrLimit < 1 {
					arrLimit = 1
				}
				idx := 1 + rng.Intn(arrLimit)
				var v LValue = LNumber(i)
				if rng.Intn(3) == 0 {
					v = LNil
				}
				tb.RawSetInt(idx, v)
				model.set(LNumber(idx), v)
			case 3: // Remove / Append (guarded against exceeding maxArr)
				if rng.Intn(2) == 0 && tb.Len() > 0 {
					n := tb.Len()
					pos := 1 + rng.Intn(n)
					tb.Remove(pos)
					for p := pos; p < n; p++ {
						model.set(LNumber(p), model.get(LNumber(p+1)))
					}
					model.set(LNumber(n), LNil)
				} else if tb.Len()+1 < maxArr {
					n := tb.Len()
					v := LNumber(i)
					tb.Append(v)
					model.set(LNumber(n+1), v)
				}
			}
			if tb.record == nil {
				t.Fatalf("shape phase A maxArr=%d step=%d: unexpectedly degraded to dictionary", maxArr, i)
			}
			if i%25 == 0 {
				model.checkExact(t, L, tb, universe, fmt.Sprintf("shapeA maxArr=%d step=%d", maxArr, i))
			}
			if i%100 == 0 {
				mode := (i / 100) % 4
				verifyPairsWithInLoopMutation(t, L, tb, model, mode, fmt.Sprintf("shapeA maxArr=%d step=%d", maxArr, i))
				if tb.record == nil {
					t.Fatalf("shape phase A maxArr=%d post-iter step=%d: unexpectedly degraded to dictionary", maxArr, i)
				}
				model.checkExact(t, L, tb, universe, fmt.Sprintf("shapeA maxArr=%d post-iter step=%d", maxArr, i))
			}
		}

		// Phase B (600 steps): explicitly trigger toDictionary() via unknown key,
		// then exercise the full key universe including sparse ints and non-strings.
		tb.RawSetString("trigger_dict_key", LNumber(9999))
		model.set(LString("trigger_dict_key"), LNumber(9999))
		if tb.record != nil {
			t.Fatalf("shape phase B maxArr=%d: expected degradation to dictionary", maxArr)
		}
		for i := 401; i <= 1000; i++ {
			op := byte(rng.Intn(12))
			keyIdx := rng.Intn(len(universe))
			runTableOp(tb, model, universe, op, keyIdx, i)
			if i%25 == 0 {
				model.checkExact(t, L, tb, universe, fmt.Sprintf("shapeB maxArr=%d step=%d", maxArr, i))
			}
			if i%100 == 0 {
				mode := (i / 100) % 4
				verifyPairsWithInLoopMutation(t, L, tb, model, mode, fmt.Sprintf("shapeB maxArr=%d step=%d", maxArr, i))
				model.checkExact(t, L, tb, universe, fmt.Sprintf("shapeB maxArr=%d post-iter step=%d", maxArr, i))
			}
		}
		model.checkExact(t, L, tb, universe, fmt.Sprintf("shape maxArr=%d final", maxArr))
		L.Close()
	}
}

func TestPropertyTypedArrayStateMachine(t *testing.T) {
	origMax := MaxArrayIndex
	defer func() { MaxArrayIndex = origMax }()

	for _, maxArr := range []int{origMax, 16, 4} {
		MaxArrayIndex = maxArr
		L := NewState()
		universe := makeKeyUniverse(L)
		extObj := &customExternalValue{id: 77}
		tblObj := L.NewTable()
		udObj := L.NewUserData()
		fnObj := L.NewFunction(func(*LState) int { return 0 })

		numGen := func(seq int) LValue {
			switch seq % 8 {
			case 0:
				return LNumber(0)
			case 1:
				return LNumber(math.Copysign(0, -1))
			case 2:
				return LNumber(math.NaN())
			case 3:
				return LNumber(math.Inf(1))
			case 4:
				return LNumber(math.Inf(-1))
			case 5:
				return LNumber(-float64(seq) - 0.5)
			default:
				return LNumber(float64(seq) + 0.25)
			}
		}
		boolGen := func(seq int) LValue {
			if seq%2 == 0 {
				return LTrue
			}
			return LFalse
		}
		mixedGen := func(seq int) LValue {
			switch seq % 11 {
			case 0:
				return LNil
			case 1:
				return LTrue
			case 2:
				return LFalse
			case 3:
				return LNumber(0)
			case 4:
				return LNumber(math.Copysign(0, -1))
			case 5:
				return LNumber(math.NaN())
			case 6:
				return LNumber(math.Inf(1))
			case 7:
				return LString(fmt.Sprintf("s%d", seq))
			case 8:
				return tblObj
			case 9:
				return udObj
			default:
				if seq%2 == 0 {
					return fnObj
				}
				return extObj
			}
		}

		// 1. Num-dominant group: stays Num across 800 ops, then upgrades once to Any.
		{
			tb := L.CreateTable(0, 0)
			model := newTableModel()
			rng := rand.New(rand.NewSource(int64(20261229 + maxArr)))
			transitions := 0
			prevKind := tb.arrayKind
			for i := 1; i <= 800; i++ {
				runTableOpWithGen(t, L, tb, model, universe, byte(rng.Intn(12)), rng.Intn(len(universe)), i, numGen)
				if tb.arrayKind != prevKind {
					transitions++
					prevKind = tb.arrayKind
				}
				if tb.arrayKind != arrKindEmpty && tb.arrayKind != arrKindNum {
					t.Fatalf("Num group maxArr=%d step=%d unexpectedly became kind=%d", maxArr, i, tb.arrayKind)
				}
				if i%50 == 0 {
					model.checkExact(t, L, tb, universe, fmt.Sprintf("num maxArr=%d step=%d", maxArr, i))
				}
				if i%200 == 0 {
					verifyPairsWithInLoopMutationGen(t, L, tb, model, (i/200)%4, fmt.Sprintf("num maxArr=%d step=%d", maxArr, i), numGen)
					model.checkExact(t, L, tb, universe, fmt.Sprintf("num maxArr=%d post-iter=%d", maxArr, i))
				}
			}
			if transitions != 1 || tb.arrayKind != arrKindNum {
				t.Fatalf("Num group maxArr=%d: expected 1 transition to Num, got transitions=%d kind=%d", maxArr, transitions, tb.arrayKind)
			}
			// Inject single heterogeneous write -> Any, then 600 mixed ops.
			tb.RawSetInt(1, LString("upgrade_num"))
			model.set(LNumber(1), LString("upgrade_num"))
			if tb.arrayKind != arrKindAny {
				t.Fatalf("Num group maxArr=%d: expected upgrade to Any, got %d", maxArr, tb.arrayKind)
			}
			for i := 801; i <= 1400; i++ {
				runTableOpWithGen(t, L, tb, model, universe, byte(rng.Intn(12)), rng.Intn(len(universe)), i, mixedGen)
				if tb.arrayKind != arrKindAny {
					t.Fatalf("Num->Any group maxArr=%d step=%d downgraded to %d", maxArr, i, tb.arrayKind)
				}
				if i%50 == 0 {
					model.checkExact(t, L, tb, universe, fmt.Sprintf("num-any maxArr=%d step=%d", maxArr, i))
				}
			}
		}

		// 2. Bool-dominant group: stays Bool across 800 ops (including case 11 and pairs mutation), then upgrades once.
		{
			tb := L.CreateTable(0, 0)
			model := newTableModel()
			rng := rand.New(rand.NewSource(int64(20261230 + maxArr)))
			transitions := 0
			prevKind := tb.arrayKind
			for i := 1; i <= 800; i++ {
				runTableOpWithGen(t, L, tb, model, universe, byte(rng.Intn(12)), rng.Intn(len(universe)), i, boolGen)
				if tb.arrayKind != prevKind {
					transitions++
					prevKind = tb.arrayKind
				}
				if tb.arrayKind != arrKindEmpty && tb.arrayKind != arrKindBool {
					t.Fatalf("Bool group maxArr=%d step=%d unexpectedly became kind=%d", maxArr, i, tb.arrayKind)
				}
				if i%50 == 0 {
					model.checkExact(t, L, tb, universe, fmt.Sprintf("bool maxArr=%d step=%d", maxArr, i))
				}
				if i%200 == 0 {
					verifyPairsWithInLoopMutationGen(t, L, tb, model, (i/200)%4, fmt.Sprintf("bool maxArr=%d step=%d", maxArr, i), boolGen)
					model.checkExact(t, L, tb, universe, fmt.Sprintf("bool maxArr=%d post-iter=%d", maxArr, i))
				}
			}
			if transitions != 1 || tb.arrayKind != arrKindBool {
				t.Fatalf("Bool group maxArr=%d: expected 1 transition to Bool, got transitions=%d kind=%d", maxArr, transitions, tb.arrayKind)
			}
			tb.RawSetInt(1, LNumber(99))
			model.set(LNumber(1), LNumber(99))
			if tb.arrayKind != arrKindAny {
				t.Fatalf("Bool group maxArr=%d: expected upgrade to Any, got %d", maxArr, tb.arrayKind)
			}
			for i := 801; i <= 1400; i++ {
				runTableOpWithGen(t, L, tb, model, universe, byte(rng.Intn(12)), rng.Intn(len(universe)), i, mixedGen)
				if tb.arrayKind != arrKindAny {
					t.Fatalf("Bool->Any group maxArr=%d step=%d downgraded to %d", maxArr, i, tb.arrayKind)
				}
				if i%50 == 0 {
					model.checkExact(t, L, tb, universe, fmt.Sprintf("bool-any maxArr=%d step=%d", maxArr, i))
				}
			}
		}

		// 3. Any-dominant group: initializes directly to Any and never transitions again.
		{
			tb := L.CreateTable(0, 0)
			model := newTableModel()
			tb.RawSetInt(1, extObj)
			model.set(LNumber(1), extObj)
			if tb.arrayKind != arrKindAny {
				t.Fatalf("Any group maxArr=%d: expected initial Any, got %d", maxArr, tb.arrayKind)
			}
			rng := rand.New(rand.NewSource(int64(20261231 + maxArr)))
			for i := 1; i <= 1000; i++ {
				runTableOpWithGen(t, L, tb, model, universe, byte(rng.Intn(12)), rng.Intn(len(universe)), i, mixedGen)
				if tb.arrayKind != arrKindAny {
					t.Fatalf("Any group maxArr=%d step=%d changed kind to %d", maxArr, i, tb.arrayKind)
				}
				if i%50 == 0 {
					model.checkExact(t, L, tb, universe, fmt.Sprintf("any maxArr=%d step=%d", maxArr, i))
				}
				if i%250 == 0 {
					verifyPairsWithInLoopMutationGen(t, L, tb, model, (i/250)%4, fmt.Sprintf("any maxArr=%d step=%d", maxArr, i), mixedGen)
					model.checkExact(t, L, tb, universe, fmt.Sprintf("any maxArr=%d post-iter=%d", maxArr, i))
				}
			}
		}
		L.Close()
	}
}

func TestPropertyParallelAssignAndFastPaths(t *testing.T) {
	L := NewState()
	defer L.Close()

	rng := rand.New(rand.NewSource(987654321))

	// 1. Randomized parallel assignments (permutations, duplicate LHS, side-effecting calls,
	//    short-circuit and/or, and parenthesized multi-return / vararg).
	for iter := 0; iter < 200; iter++ {
		nVars := 2 + rng.Intn(5)
		initVals := make([]int, nVars)
		for i := range initVals {
			initVals[i] = rng.Intn(50) - 25
		}

		// Build a random permutation/aliasing assignment with known reference outcome.
		lhsIdx := make([]int, nVars)
		rhsSrc := make([]int, nVars)
		for i := 0; i < nVars; i++ {
			lhsIdx[i] = rng.Intn(nVars)
			rhsSrc[i] = rng.Intn(nVars)
		}

		// Compute Lua semantics: evaluate all RHS left-to-right from initial state,
		// then assign to LHS right-to-left (so earlier duplicate LHS wins).
		rhsEvaluated := make([]int, nVars)
		for i := 0; i < nVars; i++ {
			switch (iter + i) % 4 {
			case 0:
				rhsEvaluated[i] = initVals[rhsSrc[i]] + (i + 1)
			case 1:
				rhsEvaluated[i] = -initVals[rhsSrc[i]]
			case 2:
				// Short-circuit: (false and 99) -> nil -> fallback via or
				if initVals[rhsSrc[i]]%2 == 0 {
					rhsEvaluated[i] = initVals[rhsSrc[i]]
				} else {
					rhsEvaluated[i] = 777
				}
			case 3:
				rhsEvaluated[i] = initVals[rhsSrc[i]]
			}
		}
		expected := append([]int(nil), initVals...)
		for i := nVars - 1; i >= 0; i-- {
			expected[lhsIdx[i]] = rhsEvaluated[i]
		}

		var sb strings.Builder
		sb.WriteString("local function id(x, y) return x, y end\n")
		sb.WriteString("local function run(...)\n  local ")
		for i := 0; i < nVars; i++ {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "v%d", i)
		}
		sb.WriteString(" = ")
		for i := 0; i < nVars; i++ {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "%d", initVals[i])
		}
		sb.WriteString("\n  ")
		for i := 0; i < nVars; i++ {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "v%d", lhsIdx[i])
		}
		sb.WriteString(" = ")
		for i := 0; i < nVars; i++ {
			if i > 0 {
				sb.WriteString(", ")
			}
			switch (iter + i) % 4 {
			case 0:
				fmt.Fprintf(&sb, "(v%d + %d)", rhsSrc[i], i+1)
			case 1:
				fmt.Fprintf(&sb, "-v%d", rhsSrc[i])
			case 2:
				fmt.Fprintf(&sb, "((v%d %% 2 == 0) and v%d or 777)", rhsSrc[i], rhsSrc[i])
			case 3:
				fmt.Fprintf(&sb, "(id(v%d, 999))", rhsSrc[i])
			}
		}
		sb.WriteString("\n  return ")
		for i := 0; i < nVars; i++ {
			if i > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "v%d", i)
		}
		sb.WriteString("\nend\nreturn run(1, 2, 3)\n")

		topBefore := L.GetTop()
		if err := L.DoString(sb.String()); err != nil {
			t.Fatalf("iter %d failed: %v\nscript:\n%s", iter, err, sb.String())
		}
		gotN := L.GetTop() - topBefore
		if gotN != nVars {
			t.Fatalf("iter %d returned %d values, want %d", iter, gotN, nVars)
		}
		for i := 0; i < nVars; i++ {
			got := int(L.ToNumber(topBefore + 1 + i))
			if got != expected[i] {
				t.Fatalf("iter %d var v%d = %d, want %d\nscript:\n%s", iter, i, got, expected[i], sb.String())
			}
		}
		L.SetTop(topBefore)
	}

	// 2. FastFunc vs wrapped non-FastFunc equivalence across tricky arguments.
	if err := L.DoString(`
		local function wrap(fn)
			return function(...) return fn(...) end
		end
		local function eq(a, b)
			if a ~= a and b ~= b then return true end -- both NaN
			return rawequal(a, b)
		end
		local function checkSame(name, fast, slow, ...)
			local ok1, r1, r2, r3 = pcall(fast, ...)
			local ok2, s1, s2, s3 = pcall(slow, ...)
			assert(ok1 == ok2, name .. " error mismatch: " .. tostring(ok1) .. " vs " .. tostring(ok2))
			if ok1 then
				assert(eq(r1, s1) and eq(r2, s2) and eq(r3, s3),
					name .. " result mismatch: " .. tostring(r1) .. " vs " .. tostring(s1))
			end
		end

		local funcs = {
			{"type", type},
			{"tonumber", tonumber},
			{"select", select},
			{"rawequal", rawequal},
			{"rawget", rawget},
			{"math.abs", math.abs},
			{"math.floor", math.floor},
			{"math.ceil", math.ceil},
			{"math.sqrt", math.sqrt},
			{"math.min", math.min},
			{"math.max", math.max},
			{"string.len", string.len},
			{"string.byte", string.byte},
			{"string.sub", string.sub},
		}
		local nan = 0/0
		local tbl = {10, 20, a = 30}
		local samples = {
			{},
			{nil},
			{0},
			{-0.0},
			{-3.5},
			{nan},
			{"abc"},
			{"abc", 1, 2},
			{"abc", -2},
			{"#", 1, nil, 3},
			{tbl, "a"},
			{tbl, 1},
			{1, 2, 3, -5, 10},
			{nan, 1},
			{1, nan},
		}
		for _, pair in ipairs(funcs) do
			local name, fn = pair[1], pair[2]
			local wfn = wrap(fn)
			for _, args in ipairs(samples) do
				checkSame(name, fn, wfn, unpack(args, 1, table.maxn(args)))
			end
		end
	`); err != nil {
		t.Fatalf("FastFunc equivalence property failed: %v", err)
	}
}

type propReentrantVal struct {
	L *LState
}

func (*propReentrantVal) String() string { return "reentrant" }
func (r *propReentrantVal) Type() LValueType {
	top := r.L.GetTop()
	r.L.SetTop(top + 250)
	r.L.SetTop(top)
	return LTUserData
}

func TestPropertyCoroutinesErrorsAndLimits(t *testing.T) {
	scripts := []string{
		`local x = 1; local function g() return x end; local ok = pcall(function() error("e") end); x = 2; assert(not ok and g() == 2)`,
		`local co = coroutine.create(function(a) local b = coroutine.yield(a + 1, a + 2); return b * 10 end); local ok, r1, r2 = coroutine.resume(co, 5); assert(ok and r1 == 6 and r2 == 7); local ok2, r3 = coroutine.resume(co, 4); assert(ok2 and r3 == 40)`,
		`local w = coroutine.wrap(function() local function boom() error("wrap-err") end; boom() end); local ok = pcall(w); assert(not ok)`,
		`local function rec(n) if n <= 0 then return 1 end return 1 + rec(n - 1) end; local ok = pcall(rec, 200); return ok`,
		`local ok = xpcall(function() error("inner") end, function() error("handler") end); assert(not ok)`,
		`local t = {}; local ok = pcall(function() return t[""] and t[""]() end); return ok`,
		`local a = type(reent); local b = (reent == reent2); assert(a == "userdata" and b == false)`,
	}

	for _, minMem := range []bool{false, true} {
		for _, regMax := range []int{0, 512} {
			for idx, src := range scripts {
				L := NewState(Options{
					RegistrySize:        128,
					RegistryMaxSize:     regMax,
					CallStackSize:       64,
					MinimizeStackMemory: minMem,
				})
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				L.SetContext(ctx)
				if regMax > 0 {
					L.SetGlobal("reent", &propReentrantVal{L: L})
					L.SetGlobal("reent2", &propReentrantVal{L: L})
				} else {
					L.SetGlobal("reent", L.NewUserData())
					L.SetGlobal("reent2", L.NewUserData())
				}

				topBefore := L.GetTop()
				_ = L.DoString(src)
				L.SetTop(topBefore)

				// Verify thread state invariants and reusability after every run.
				if L.G.CurrentThread != L {
					cancel()
					L.Close()
					t.Fatalf("minMem=%v regMax=%d script=%d: CurrentThread corrupted", minMem, regMax, idx)
				}
				if L.GetTop() != topBefore {
					cancel()
					L.Close()
					t.Fatalf("minMem=%v regMax=%d script=%d: GetTop()=%d want %d", minMem, regMax, idx, L.GetTop(), topBefore)
				}
				if err := L.DoString(`return 40 + 2`); err != nil {
					cancel()
					L.Close()
					t.Fatalf("minMem=%v regMax=%d script=%d: state unusable after run: %v", minMem, regMax, idx, err)
				}
				if got := L.ToNumber(-1); got != 42 {
					cancel()
					L.Close()
					t.Fatalf("minMem=%v regMax=%d script=%d: follow-up returned %v, want 42", minMem, regMax, idx, got)
				}
				L.Pop(1)
				cancel()
				L.Close()
			}
		}
	}
}

// FuzzCompile verifies that compiling arbitrary Lua source never triggers a Go panic.
func FuzzCompile(f *testing.F) {
	seeds := []string{
		`return 1 + 2`,
		`local a, b = 1, 2; a, b = b, a; return a, b`,
		`local function f(a, ...) a = (...); return (f()) end`,
		`local t = {}; t, t.x = f()`,
		`while true do do local x = 1; local g = function() return x end; break end end`,
		`::start:: local x = 1; if x < 0 then goto start end`,
		`for k, v in pairs({a = 1, [2] = 3}) do end`,
		`return f(` + strings.Repeat("nil,", 260) + `t[true])`,
		`local x = t.a and 1 or 2`,
		`if then end end (((`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	L := NewState()
	f.Cleanup(L.Close)

	f.Fuzz(func(t *testing.T, src string) {
		if len(src) > 32*1024 {
			return
		}
		_, _ = L.LoadString(src)
	})
}

// FuzzTableOps decodes byte streams into LTable mutations and in-loop iterations,
// checking consistency against the shadow model after every sequence.
func FuzzTableOps(f *testing.F) {
	f.Add([]byte{0, 1, 0, 2, 0, 3, 4, 40, 8, 3, 8, 2, 5, 1, 9, 0})
	f.Add([]byte{11, 0, 0, 45, 0, 46, 2, 45, 10, 0, 6, 1, 7, 2, 8, 1})
	f.Add([]byte{5, 0, 5, 1, 9, 0, 0, 60, 2, 60, 10, 0})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 2 || len(data) > 512 {
			return
		}
		L := NewState()
		defer L.Close()

		universe := makeKeyUniverse(L)
		var tb *LTable
		model := newTableModel()
		if data[0]%2 == 1 {
			if err := L.DoString(`__fuzz_shape = { a = 1, b = nil, c = 2, k1 = 3, k2 = 4 }`); err != nil {
				t.Fatal(err)
			}
			tb = L.GetGlobal("__fuzz_shape").(*LTable)
			model.set(LString("a"), LNumber(1))
			model.set(LString("c"), LNumber(2))
			model.set(LString("k1"), LNumber(3))
			model.set(LString("k2"), LNumber(4))
		} else {
			tb = L.NewTable()
		}

		for i := 0; i+1 < len(data); i += 2 {
			op := data[i]
			arg := int(data[i+1])
			if op%16 == 15 {
				verifyPairsWithInLoopMutation(t, L, tb, model, arg%4, fmt.Sprintf("fuzz-op-%d", i))
			} else {
				runTableOp(tb, model, universe, op, arg, i+1)
			}
		}
		model.checkExact(t, L, tb, universe, "fuzz-final")
	})
}

// FuzzExecuteProtected builds bounded Lua snippets from fuzzer bytes and ensures
// protected execution under tight context/resource limits never escapes with a Go panic.
func FuzzExecuteProtected(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{10, 20, 30, 40, 50, 60, 70, 80})
	f.Add([]byte{255, 128, 64, 32, 16, 8, 4, 2})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) < 4 || len(data) > 128 {
			return
		}
		var sb strings.Builder
		sb.WriteString("local a, b, c = 1, 2, 3\nlocal t = {1, 2, 3, x = 10, y = 20}\n")
		sb.WriteString("local function h(u, v) return v, u end\n")

		steps := len(data) / 2
		if steps > 16 {
			steps = 16
		}
		for i := 0; i < steps; i++ {
			op := data[2*i] % 10
			arg := int(data[2*i+1])
			switch op {
			case 0:
				fmt.Fprintf(&sb, "a, b, c = b + %d, c - %d, (h(a, b))\n", arg%7, arg%5)
			case 1:
				fmt.Fprintf(&sb, "t[%d] = a + b\n", (arg%16)-2)
			case 2:
				fmt.Fprintf(&sb, "t.x, t.y = t.y, t.x\n")
			case 3:
				fmt.Fprintf(&sb, "table.insert(t, %d, %d)\n", (arg%6)+1, arg)
			case 4:
				fmt.Fprintf(&sb, "table.remove(t, %d)\n", arg%6)
			case 5:
				fmt.Fprintf(&sb, "for k, v in pairs(t) do if k == %d then t[k] = nil end end\n", arg%8)
			case 6:
				fmt.Fprintf(&sb, "local co = coroutine.create(function(z) coroutine.yield(z); return z + 1 end); coroutine.resume(co, %d); coroutine.resume(co)\n", arg)
			case 7:
				fmt.Fprintf(&sb, "local ok = pcall(function() if %d %% 2 == 0 then error('boom') end return a end)\n", arg)
			case 8:
				fmt.Fprintf(&sb, "a = (t.missing and %d) or (b and c)\n", arg)
			case 9:
				fmt.Fprintf(&sb, "c = math.min(a or 0, b or 0, %d) + #tostring(a)\n", arg)
			}
		}
		sb.WriteString("return a, b, c\n")

		L := NewState(Options{
			RegistrySize:        128,
			RegistryMaxSize:     512,
			CallStackSize:       64,
			MinimizeStackMemory: data[0]%2 == 1,
		})
		defer L.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		L.SetContext(ctx)

		_ = L.DoString(sb.String())
		if L.G.CurrentThread != L {
			t.Fatalf("CurrentThread corrupted after fuzz execution")
		}
	})
}
