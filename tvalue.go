package lua

import (
	"fmt"
	"math"
	"reflect"
	"unsafe"
)

// tvalue is a Go-GC-safe 16-byte tagged representation for all Lua values.
//
// Layout invariants:
//   - When ptr == nil: scalar value stored in bits.
//   - bits < tagNil: IEEE-754 float64 (LNumber). Canonical NaN is < tagNil.
//   - bits == tagNil:   Lua nil
//   - bits == tagFalse: Lua false
//   - bits == tagTrue:  Lua true
//   - When ptr != nil: ptr is a real Go pointer (100% visible to Go GC);
//     top 8 bits of bits hold the type tag:
//   - LTString:   ptr = unsafe.StringData(s) (or &emptyStringSentinel when len==0),
//     low 56 bits of bits = uint64(len(s)).
//   - LTTable:    ptr = unsafe.Pointer(*LTable)
//   - LTFunction: ptr = unsafe.Pointer(*LFunction)
//   - LTUserData: ptr = unsafe.Pointer(*LUserData)
//   - LTThread:   ptr = unsafe.Pointer(*LState)
//   - LTChannel:  ptr = unsafe.Pointer(*channelBox)
//   - tagExternalKind: ptr = unsafe.Pointer(*externalBox) for custom user LValue types.
type tvalue struct {
	ptr  unsafe.Pointer
	bits uint64
}

const (
	// Scalar tags (ptr == nil). Hardware FP instructions never produce NaNs >= 0xfff9_0000_0000_0000.
	tagNil   uint64 = 0xfff9_0000_0000_0000
	tagFalse uint64 = 0xfff9_0000_0000_0001
	tagTrue  uint64 = 0xfff9_0000_0000_0002

	canonicalNaNBits uint64 = 0x7ff8_0000_0000_0001

	// Pointer tags (ptr != nil), stored in top 8 bits of bits.
	tagShift        = 56
	tagPtrMask      = uint64(0xff) << tagShift
	strLenMask      = (uint64(1) << tagShift) - 1
	tagString       = uint64(LTString) << tagShift
	tagTable        = uint64(LTTable) << tagShift
	tagFunction     = uint64(LTFunction) << tagShift
	tagUserData     = uint64(LTUserData) << tagShift
	tagThread       = uint64(LTThread) << tagShift
	tagChannel      = uint64(LTChannel) << tagShift
	tagExternalKind = 9
	tagExternal     = uint64(tagExternalKind) << tagShift
)

var (
	valNil   = tvalue{bits: tagNil}
	valFalse = tvalue{bits: tagFalse}
	valTrue  = tvalue{bits: tagTrue}
	valZero  = tvalue{bits: 0}

	// Non-nil sentinel pointer for empty strings so all string Values have ptr != nil.
	emptyStringSentinel byte

	valTypeStrs = [9]tvalue{}
)

type channelBox struct {
	ch LChannel
}

type externalBox struct {
	v LValue
}

func init() {
	for i := 0; i < 9; i++ {
		valTypeStrs[i] = valString(lValueNames[i])
	}
}

// Fast constructors.

func valNumber(n LNumber) tvalue {
	return tvalue{bits: math.Float64bits(float64(n))}
}

func valNumberSafe(n LNumber) tvalue {
	if n != n {
		return tvalue{bits: canonicalNaNBits}
	}
	return tvalue{bits: math.Float64bits(float64(n))}
}

func valBool(b bool) tvalue {
	if b {
		return valTrue
	}
	return valFalse
}

func valString(s string) tvalue {
	n := len(s)
	if n == 0 {
		return tvalue{ptr: unsafe.Pointer(&emptyStringSentinel), bits: tagString}
	}
	return tvalue{
		ptr:  unsafe.Pointer(unsafe.StringData(s)),
		bits: tagString | uint64(n),
	}
}

func valTable(tb *LTable) tvalue {
	return tvalue{ptr: unsafe.Pointer(tb), bits: tagTable}
}

func valFunction(fn *LFunction) tvalue {
	return tvalue{ptr: unsafe.Pointer(fn), bits: tagFunction}
}

func valUserData(ud *LUserData) tvalue {
	return tvalue{ptr: unsafe.Pointer(ud), bits: tagUserData}
}

func valThread(ls *LState) tvalue {
	return tvalue{ptr: unsafe.Pointer(ls), bits: tagThread}
}

func valChannel(ch LChannel) tvalue {
	return tvalue{ptr: unsafe.Pointer(&channelBox{ch: ch}), bits: tagChannel}
}

// Zero-write-barrier slot setters when destination previously held a non-pointer.

func setSlotNumber(slot *tvalue, n LNumber) {
	slot.bits = math.Float64bits(float64(n))
	if slot.ptr != nil {
		slot.ptr = nil
	}
}

func setSlotBits(slot *tvalue, bits uint64) {
	slot.bits = bits
	if slot.ptr != nil {
		slot.ptr = nil
	}
}

const tvalueSize = unsafe.Sizeof(tvalue{})

// arrayValueKind classifies a tvalue strictly by raw pointer/bit tags without
// calling v.Type(). Returns arrKindEmpty for nil; all pointer-bearing values
// (including external LValues) unconditionally classify as arrKindAny.
func arrayValueKind(v tvalue) uint8 {
	if v.ptr != nil {
		return arrKindAny
	}
	if v.bits < tagNil {
		return arrKindNum
	}
	if v.bits == tagFalse || v.bits == tagTrue {
		return arrKindBool
	}
	return arrKindEmpty
}

// safeRawTypeName returns a type name strictly from raw tvalue tags without
// invoking external LValue.Type() (preventing re-entrancy on error paths).
func safeRawTypeName(v tvalue) string {
	if v.ptr != nil {
		k := v.bits >> tagShift
		if k <= uint64(LTChannel) {
			return lValueNames[k]
		}
		return "external"
	}
	if v.bits < tagNil {
		return lValueNames[LTNumber]
	}
	if v.bits == tagNil {
		return lValueNames[LTNil]
	}
	if v.bits <= tagTrue {
		return lValueNames[LTBool]
	}
	return lValueNames[LTNil]
}

func setSlotNil(slot *tvalue) {
	if slot.ptr != nil {
		slot.ptr = nil
	}
	slot.bits = tagNil
}

func setSlotBool(slot *tvalue, b bool) {
	if slot.ptr != nil {
		slot.ptr = nil
	}
	if b {
		slot.bits = tagTrue
	} else {
		slot.bits = tagFalse
	}
}

// Fast type predicates and extractors.

func (v tvalue) isNil() bool {
	return v.ptr == nil && v.bits == tagNil
}

func (v tvalue) isFalse() bool {
	return v.ptr == nil && (v.bits|1) == tagFalse
}

func (v tvalue) asBool() bool {
	return v.ptr != nil || (v.bits|1) != tagFalse
}

func (v tvalue) isNumber() bool {
	return v.ptr == nil && v.bits < tagNil
}

func (v tvalue) number() LNumber {
	return LNumber(math.Float64frombits(v.bits))
}

func (v tvalue) isString() bool {
	return v.ptr != nil && (v.bits&tagPtrMask) == tagString
}

func (v tvalue) str() string {
	return unsafe.String((*byte)(v.ptr), int(v.bits&strLenMask))
}

func (v tvalue) isTable() bool {
	return v.ptr != nil && v.bits == tagTable
}

func (v tvalue) table() *LTable {
	return (*LTable)(v.ptr)
}

func (v tvalue) isFunction() bool {
	return v.ptr != nil && v.bits == tagFunction
}

func (v tvalue) function() *LFunction {
	return (*LFunction)(v.ptr)
}

func (v tvalue) isUserData() bool {
	return v.ptr != nil && v.bits == tagUserData
}

func (v tvalue) userData() *LUserData {
	return (*LUserData)(v.ptr)
}

func (v tvalue) isThread() bool {
	return v.ptr != nil && v.bits == tagThread
}

func (v tvalue) thread() *LState {
	return (*LState)(v.ptr)
}

func (v tvalue) isChannel() bool {
	return v.ptr != nil && v.bits == tagChannel
}

func (v tvalue) channel() LChannel {
	return (*channelBox)(v.ptr).ch
}

func (v tvalue) isExternal() bool {
	return v.ptr != nil && v.bits == tagExternal
}

func (v tvalue) Type() LValueType {
	if v.ptr != nil {
		k := v.bits >> tagShift
		if k <= uint64(LTChannel) {
			return LValueType(k)
		}
		return (*externalBox)(v.ptr).v.Type()
	}
	if v.bits < tagNil {
		return LTNumber
	}
	if v.bits == tagNil {
		return LTNil
	}
	if v.bits <= tagTrue {
		return LTBool
	}
	return LTNil
}

func (v tvalue) String() string {
	if v.ptr != nil {
		switch v.bits >> tagShift {
		case uint64(LTString):
			return v.str()
		case uint64(LTTable):
			return fmt.Sprintf("table: %p", (*LTable)(v.ptr))
		case uint64(LTFunction):
			return fmt.Sprintf("function: %p", (*LFunction)(v.ptr))
		case uint64(LTUserData):
			return fmt.Sprintf("userdata: %p", (*LUserData)(v.ptr))
		case uint64(LTThread):
			return fmt.Sprintf("thread: %p", (*LState)(v.ptr))
		case uint64(LTChannel):
			return (*channelBox)(v.ptr).ch.String()
		default:
			return (*externalBox)(v.ptr).v.String()
		}
	}
	if v.bits < tagNil {
		return v.number().String()
	}
	if v.bits == tagNil {
		return "nil"
	}
	if v.bits == tagTrue {
		return "true"
	}
	if v.bits == tagFalse {
		return "false"
	}
	return "nil"
}

func valCanConvToString(v tvalue) bool {
	return (v.ptr == nil && v.bits < tagNil) || (v.ptr != nil && (v.bits&tagPtrMask) == tagString)
}

func valAsString(v tvalue) string {
	if v.ptr != nil {
		if (v.bits & tagPtrMask) == tagString {
			return v.str()
		}
		return ""
	}
	if v.bits < tagNil {
		return v.number().String()
	}
	return ""
}

func valAsNumber(v tvalue) LNumber {
	if v.ptr == nil && v.bits < tagNil {
		return v.number()
	}
	if v.ptr != nil && (v.bits&tagPtrMask) == tagString {
		if num, err := parseNumber(v.str()); err == nil {
			return num
		}
	}
	return 0
}

func valRawEqual(a, b tvalue) bool {
	if a.ptr == nil {
		if b.ptr != nil {
			return false
		}
		if a.bits < tagNil {
			if b.bits < tagNil {
				return math.Float64frombits(a.bits) == math.Float64frombits(b.bits)
			}
			return false
		}
		return a.bits == b.bits
	}
	if b.ptr == nil {
		return false
	}
	if a.bits != b.bits {
		return false
	}
	if a.bits == tagExternal {
		return (*externalBox)(a.ptr).v == (*externalBox)(b.ptr).v
	}
	if a.ptr == b.ptr {
		return true
	}
	switch a.bits >> tagShift {
	case uint64(LTString):
		return a.str() == b.str()
	case uint64(LTChannel):
		return (*channelBox)(a.ptr).ch == (*channelBox)(b.ptr).ch
	default:
		return false
	}
}

func hashValue(v tvalue) uint32 {
	if v.ptr == nil {
		if v.bits < tagNil {
			bits := v.bits
			if bits == 0x8000000000000000 {
				bits = 0
			}
			h := uint32(bits) ^ uint32(bits>>32)
			h ^= h >> 16
			h *= 0x85ebca6b
			h ^= h >> 13
			return h
		}
		if v.bits == tagTrue {
			return 0x9e3779b9
		}
		return 0x7f4a7c15
	}
	switch v.bits >> tagShift {
	case uint64(LTString):
		return hashString(v.str())
	case uint64(LTChannel):
		ch := (*channelBox)(v.ptr).ch
		p := uint64(*(*uintptr)(unsafe.Pointer(&ch)))
		h := uint32(p>>3) ^ uint32(p>>35)
		h ^= h >> 16
		h *= 0x85ebca6b
		h ^= h >> 13
		return h
	case tagExternalKind:
		return hashExternalValue((*externalBox)(v.ptr).v)
	default:
		p := uint64(uintptr(v.ptr))
		h := uint32(p>>3) ^ uint32(p>>35)
		h ^= h >> 16
		h *= 0x85ebca6b
		h ^= h >> 13
		return h
	}
}

func mixHash64(h uint32, x uint64) uint32 {
	h ^= uint32(x)
	h *= 16777619
	h ^= uint32(x >> 32)
	h *= 16777619
	return h
}

func hashReflectValue(h uint32, rv reflect.Value) uint32 {
	if !rv.IsValid() {
		return mixHash64(h, 0)
	}
	switch rv.Kind() {
	case reflect.Ptr, reflect.Chan, reflect.UnsafePointer:
		return mixHash64(h, uint64(rv.Pointer()))
	case reflect.Bool:
		if rv.Bool() {
			return mixHash64(h, 1)
		}
		return mixHash64(h, 0)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return mixHash64(h, uint64(rv.Int()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return mixHash64(h, rv.Uint())
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		if f == 0 {
			f = 0
		}
		return mixHash64(h, math.Float64bits(f))
	case reflect.Complex64, reflect.Complex128:
		c := rv.Complex()
		re, im := real(c), imag(c)
		if re == 0 {
			re = 0
		}
		if im == 0 {
			im = 0
		}
		h = mixHash64(h, math.Float64bits(re))
		return mixHash64(h, math.Float64bits(im))
	case reflect.String:
		h = mixHash64(h, uint64(hashString(rv.String())))
		return mixHash64(h, uint64(rv.Len()))
	case reflect.Array:
		for i := 0; i < rv.Len(); i++ {
			h = hashReflectValue(h, rv.Index(i))
		}
		return h
	case reflect.Struct:
		for i := 0; i < rv.NumField(); i++ {
			h = hashReflectValue(h, rv.Field(i))
		}
		return h
	case reflect.Interface:
		if rv.IsNil() {
			return mixHash64(h, 0)
		}
		return hashReflectValue(h, rv.Elem())
	default:
		return mixHash64(h, uint64(rv.Kind()))
	}
}

func hashExternalValue(lv LValue) uint32 {
	if lv == nil {
		return 0
	}
	rv := reflect.ValueOf(lv)
	rt := rv.Type()
	h := uint32(2166136261)
	h = mixHash64(h, uint64(hashString(rt.PkgPath())))
	h = mixHash64(h, uint64(hashString(rt.String())))
	h = hashReflectValue(h, rv)
	h ^= h >> 16
	h *= 0x85ebca6b
	h ^= h >> 13
	return h
}

// Boundary conversions between Go LValue interface and internal 16B tvalue.

func valFromLValue(lv LValue) tvalue {
	if lv == nil || lv == LNil {
		return valNil
	}
	switch v := lv.(type) {
	case LNumber:
		return valNumberSafe(v)
	case LString:
		return valString(string(v))
	case LBool:
		if v {
			return valTrue
		}
		return valFalse
	case *LTable:
		if v == nil {
			return valNil
		}
		return valTable(v)
	case *LFunction:
		if v == nil {
			return valNil
		}
		return valFunction(v)
	case *LUserData:
		if v == nil {
			return valNil
		}
		return valUserData(v)
	case *LState:
		if v == nil {
			return valNil
		}
		return valThread(v)
	case LChannel:
		return valChannel(v)
	case *LNilType:
		return valNil
	case tvalue:
		return v
	case *tvalue:
		if v == nil {
			return valNil
		}
		return *v
	default:
		return tvalue{ptr: unsafe.Pointer(&externalBox{v: lv}), bits: tagExternal}
	}
}

func valToLValue(v tvalue) LValue {
	if v.ptr == nil {
		if v.bits < tagNil {
			n := v.number()
			if n >= preloadMin && n < preloadMax {
				iv := int(n)
				if LNumber(iv) == n && (iv != 0 || v.bits != 0x8000000000000000) {
					return preloads[iv-int(preloadMin)]
				}
			}
			return n
		}
		if v.bits == tagNil {
			return LNil
		}
		if v.bits == tagTrue {
			return LTrue
		}
		if v.bits == tagFalse {
			return LFalse
		}
		return LNil
	}
	switch v.bits >> tagShift {
	case uint64(LTString):
		n := int(v.bits & strLenMask)
		if n == 0 {
			return emptyLString
		}
		return LString(unsafe.String((*byte)(v.ptr), n))
	case uint64(LTTable):
		return (*LTable)(v.ptr)
	case uint64(LTFunction):
		return (*LFunction)(v.ptr)
	case uint64(LTUserData):
		return (*LUserData)(v.ptr)
	case uint64(LTThread):
		return (*LState)(v.ptr)
	case uint64(LTChannel):
		return (*channelBox)(v.ptr).ch
	default:
		return (*externalBox)(v.ptr).v
	}
}
