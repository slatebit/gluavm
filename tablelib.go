package lua

import (
	"sort"
	"strings"
)

func OpenTable(L *LState) int {
	tabmod := L.registerModuleFast(TabLibName, tableFuncs, map[string]uint8{
		"insert": ffTableInsert,
		"remove": ffTableRemove,
	})
	L.Push(tabmod)
	return 1
}

var tableFuncs = map[string]LGFunction{
	"getn":   tableGetN,
	"concat": tableConcat,
	"insert": tableInsert,
	"maxn":   tableMaxN,
	"remove": tableRemove,
	"sort":   tableSort,
}

func tableSort(L *LState) int {
	tbl := L.CheckTable(1)
	fn := L.OptFunction(2, nil)
	n := tbl.Len()
	if n <= 1 {
		return 0
	}
	if n <= len(tbl.array) {
		sort.Sort(valueArraySorter{L, fn, tbl.array[:n]})
		return 0
	}
	sort.Sort(tableSparseSorter{L, fn, tbl, n})
	return 0
}

func tableGetN(L *LState) int {
	L.Push(LNumber(L.CheckTable(1).Len()))
	return 1
}

func tableMaxN(L *LState) int {
	L.Push(LNumber(L.CheckTable(1).MaxN()))
	return 1
}

func tableRemove(L *LState) int {
	tbl := L.CheckTable(1)
	if L.GetTop() == 1 {
		L.Push(tbl.Remove(-1))
	} else {
		L.Push(tbl.Remove(L.CheckInt(2)))
	}
	return 1
}

func tableConcat(L *LState) int {
	tbl := L.CheckTable(1)
	sep := L.OptString(2, "")
	i := L.OptInt(3, 1)
	j := L.OptInt(4, tbl.Len())
	if i > j {
		L.Push(emptyLString)
		return 1
	}
	var buf strings.Builder
	for k := i; k <= j; k++ {
		v := tbl.rawGetIntV(k)
		if !valCanConvToString(v) {
			L.RaiseError("invalid value (%s) at index %d in table for concat", v.Type().String(), k)
		}
		if k != i && len(sep) > 0 {
			buf.WriteString(sep)
		}
		if v.isString() {
			buf.WriteString(v.str())
		} else {
			buf.WriteString(v.number().String())
		}
	}
	L.reg.PushV(valString(buf.String()))
	return 1
}

func tableInsert(L *LState) int {
	tbl := L.CheckTable(1)
	nargs := L.GetTop()
	if nargs == 1 {
		L.RaiseError("wrong number of arguments")
	}

	if L.GetTop() == 2 {
		tbl.Append(L.Get(2))
		return 0
	}
	tbl.Insert(int(L.CheckInt(2)), L.CheckAny(3))
	return 0
}

//
