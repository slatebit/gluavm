package lua

import (
	"math"
	"slices"
	"sort"
	"strings"
	"unsafe"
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
	if fn == nil && n <= tbl.arrLen {
		switch tbl.arrayKind {
		case arrKindNum:
			nums := unsafe.Slice((*uint64)(tbl.arrData), n)
			pureFinite := true
			for _, bits := range nums {
				if bits == tagNil {
					pureFinite = false
					break
				}
				f := math.Float64frombits(bits)
				if f != f {
					pureFinite = false
					break
				}
			}
			if pureFinite {
				slices.SortFunc(nums, func(a, b uint64) int {
					fa := math.Float64frombits(a)
					fb := math.Float64frombits(b)
					if fa < fb {
						return -1
					}
					if fa > fb {
						return 1
					}
					return 0
				})
				return 0
			}
		case arrKindAny:
			vals := unsafe.Slice((*tvalue)(tbl.arrData), n)
			if vals[0].isNumber() {
				pureFinite := true
				for _, v := range vals {
					if !v.isNumber() {
						pureFinite = false
						break
					}
					f := math.Float64frombits(v.bits)
					if f != f {
						pureFinite = false
						break
					}
				}
				if pureFinite {
					slices.SortFunc(vals, func(a, b tvalue) int {
						fa := math.Float64frombits(a.bits)
						fb := math.Float64frombits(b.bits)
						if fa < fb {
							return -1
						}
						if fa > fb {
							return 1
						}
						return 0
					})
					return 0
				}
			} else if vals[0].isString() {
				allStrings := true
				for _, v := range vals {
					if !v.isString() {
						allStrings = false
						break
					}
				}
				if allStrings {
					slices.SortFunc(vals, func(a, b tvalue) int {
						sa := a.str()
						sb := b.str()
						if sa < sb {
							return -1
						}
						if sa > sb {
							return 1
						}
						return 0
					})
					return 0
				}
			}
		}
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
