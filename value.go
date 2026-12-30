package lua

import (
	"context"
	"fmt"
	"unsafe"
)

type LValueType int

const (
	LTNil LValueType = iota
	LTBool
	LTNumber
	LTString
	LTFunction
	LTUserData
	LTThread
	LTTable
	LTChannel
)

var lValueNames = [9]string{"nil", "boolean", "number", "string", "function", "userdata", "thread", "table", "channel"}

func (vt LValueType) String() string {
	idx := int(vt)
	if idx < 0 || idx >= len(lValueNames) {
		return fmt.Sprintf("type(%d)", idx)
	}
	return lValueNames[idx]
}

type LValue interface {
	String() string
	Type() LValueType
}

// LVIsFalse returns true if a given LValue is a nil or false otherwise false.
func LVIsFalse(v LValue) bool { return v == LNil || v == LFalse }

// LVIsFalse returns false if a given LValue is a nil or false otherwise true.
func LVAsBool(v LValue) bool { return v != LNil && v != LFalse }

// LVAsString returns string representation of a given LValue
// if the LValue is a string or number, otherwise an empty string.
func LVAsString(v LValue) string {
	switch sn := v.(type) {
	case LString, LNumber:
		return sn.String()
	default:
		return ""
	}
}

// LVCanConvToString returns true if a given LValue is a string or number
// otherwise false.
func LVCanConvToString(v LValue) bool {
	switch v.(type) {
	case LString, LNumber:
		return true
	default:
		return false
	}
}

// LVAsNumber tries to convert a given LValue to a number.
func LVAsNumber(v LValue) LNumber {
	switch lv := v.(type) {
	case LNumber:
		return lv
	case LString:
		if num, err := parseNumber(string(lv)); err == nil {
			return num
		}
	}
	return LNumber(0)
}

type LNilType struct{}

func (nl *LNilType) String() string   { return "nil" }
func (nl *LNilType) Type() LValueType { return LTNil }

var LNil = LValue(&LNilType{})

type LBool bool

func (bl LBool) String() string {
	if bool(bl) {
		return "true"
	}
	return "false"
}
func (bl LBool) Type() LValueType { return LTBool }

var LTrue = LBool(true)
var LFalse = LBool(false)

type LString string

func (st LString) String() string   { return string(st) }
func (st LString) Type() LValueType { return LTString }

// fmt.Formatter interface
func (st LString) Format(f fmt.State, c rune) {
	switch c {
	case 'd', 'i':
		if nm, err := parseNumber(string(st)); err != nil {
			defaultFormat(nm, f, 'd')
		} else {
			defaultFormat(string(st), f, 's')
		}
	default:
		defaultFormat(string(st), f, c)
	}
}

func (nm LNumber) String() string {
	if isInteger(nm) {
		return fmt.Sprint(int64(nm))
	}
	return fmt.Sprint(float64(nm))
}

func (nm LNumber) Type() LValueType { return LTNumber }

// fmt.Formatter interface
func (nm LNumber) Format(f fmt.State, c rune) {
	switch c {
	case 'q', 's':
		defaultFormat(nm.String(), f, c)
	case 'b', 'c', 'd', 'o', 'x', 'X', 'U':
		defaultFormat(int64(nm), f, c)
	case 'e', 'E', 'f', 'F', 'g', 'G':
		defaultFormat(float64(nm), f, c)
	case 'i':
		defaultFormat(int64(nm), f, 'd')
	default:
		if isInteger(nm) {
			defaultFormat(int64(nm), f, c)
		} else {
			defaultFormat(float64(nm), f, c)
		}
	}
}

const (
	nodeEmpty uint8 = iota
	nodeLive
	nodeDead
)

const (
	nodeFlagArrayEligible uint8 = 1 << 0
	nodeFlagWatched       uint8 = 1 << 1 // live string key in a tableFlagWatchedKeys table has a stable slot
	nodeFlagAutoWatched   uint8 = 1 << 2 // nodeFlagWatched granted automatically on first table-value insert
)

type hashNode struct {
	key   tvalue
	val   tvalue
	hash  uint32
	state uint8
	flags uint8
}

type LTable struct {
	Metatable LValue

	record    *shapeStorage
	arrData   unsafe.Pointer
	arrLen    int
	arrayKind uint8
	nomm      uint8
	flags     uint8
	hashCount uint32

	nodes        []hashNode
	arrCap       int
	hashUsed     uint32
	intHashCount uint32

	removedHigh int
	ver         uint64
	icID        uint64
}

const (
	arrKindEmpty uint8 = 0 // arrData == nil, arrLen == 0; arrCap holds deferred pre-alloc hint (>= 0)
	arrKindNum   uint8 = 1 // arrData -> []uint64 (IEEE-754 float64 bits; tagNil = nil hole), noscan
	arrKindBool  uint8 = 2 // arrData -> []uint8  (0 = nil hole, 1 = false, 2 = true), noscan
	arrKindAny   uint8 = 3 // arrData -> []tvalue (general Lua values), scan (terminal)
)

const (
	tableFlagEverDict          uint8 = 1 << 0 // permanently set once a table allocates Dictionary nodes
	tableFlagExplicitArrayCap  uint8 = 1 << 1 // set on positive initial acap; cleared on first auto-growth beyond it
	tableFlagWatchedKeys       uint8 = 1 << 2 // per-node nodeFlagWatched is active on this Dictionary table
	tableFlagWatchedAll        uint8 = 1 << 3 // all live string keys in this Dictionary table have stable slots
	tableFlagAutoWatchDisabled uint8 = 1 << 4 // one-shot disarm for automatic table-global watching
	tableFlagWatchedMask       uint8 = tableFlagWatchedKeys | tableFlagWatchedAll
)

func isStandardNoMeta(mt LValue) bool {
	m, isM := mt.(*LNilType)
	n, isN := LNil.(*LNilType)
	return (isN && isM && m == n) || (!isN && mt == LNil)
}

func (tb *LTable) String() string   { return fmt.Sprintf("table: %p", tb) }
func (tb *LTable) Type() LValueType { return LTTable }

type LFunction struct {
	IsG       bool
	ffid      uint8
	Env       *LTable
	Proto     *FunctionProto
	GFunction LGFunction
	Upvalues  []*Upvalue
}
type LGFunction func(*LState) int

func (fn *LFunction) String() string   { return fmt.Sprintf("function: %p", fn) }
func (fn *LFunction) Type() LValueType { return LTFunction }

type Global struct {
	MainThread    *LState
	CurrentThread *LState
	Registry      *LTable
	Global        *LTable

	builtinMts [9]LValue
	extMts     map[LValueType]LValue
	tempFiles       []*lFile
	shapePool       *shapePool
	gccount         int32
	inOpenLibs      bool
	openLibsCreated [numStdlibWatchedModules]*LTable // transient stdlib tables created by active OpenLibs, zeroed on exit
}

const (
	icFlagShape      uint32 = 1 << 31
	icFlagTransition uint32 = 1 << 30
	icModeMask       uint32 = icFlagShape | icFlagTransition

	icModeDict       uint32 = 0
	icModeTransition uint32 = icFlagTransition
	icModeShape      uint32 = icFlagShape
	icModeProto      uint32 = icFlagShape | icFlagTransition

	// Read-only global IC modes sharing bit 30 (icFlagTransition is write-only on OP_SETTABLEKS).
	// On OP_GETGLOBALKS: b == 0 encodes 1-hop stable slot; b != 0 encodes 2-hop fused lookup.
	icModeStableSlot uint32 = icFlagTransition
	icStableSlotMask uint32 = (1 << 30) - 1
	icGksShapeBit    uint32 = 1 << 29
	icGksEnvShift           = 14
	icGksEnvMask     uint32 = (1 << 15) - 1 // 0..32767
	icGksModMask     uint32 = (1 << 14) - 1 // 0..16383

	icBitToggle   uint32 = 1 << 12 // toggles 2-way Shape/Proto IC victim slot on 3+ polymorphism
	icSlotMask    uint32 = 0x3f    // 6 bits: 0..31 live/own-nil/proto slot; 63 = icSlotMissing
	icSlot1Shift         = 6
	icSlotMissing uint32 = 63 // read-only sentinel: key structurally absent from shape

	// Shape-mode-only metadata bits in [23:13] (invisible to mainLoop hits and Dict mode).
	// On write PCs [14:13] counts Transition pressure; on read PCs [22:17] counts cumulative
	// Proto accesses when a positive own-field way is active (preserving ownSlot + MustBeNil
	// coexistence), and bit 23 marks a MustBeNil entry demoted from a failing Proto IC.
	icShapeTransShift          = 13
	icShapeTransMask    uint32 = 3 << icShapeTransShift // [14:13]: 2-bit transition pressure counter
	icShapeTransStep    uint32 = 1 << icShapeTransShift
	icWay0LowPrio       uint32 = 1 << 15 // way 0 installed by a nil/missing read
	icWay1LowPrio       uint32 = 1 << 16 // way 1 installed by a nil/missing read
	icShapeProtoShift          = 17
	icShapeProtoMask    uint32 = 0x3f << icShapeProtoShift // [22:17]: 6-bit cumulative Proto pressure (64 visits)
	icShapeProtoStep    uint32 = 1 << icShapeProtoShift
	icShapeProtoDemoted uint32 = 1 << 23 // [23]: MustBeNil demoted after Proto validation failures

	icTransIdxShift        = 6
	icTransIdxMask  uint32 = 0xfff // 12 bits [17:6]: 1..4095 index into shapePool.nodes

	// Proto-mode-only metadata bits in [29:13] (mode 11: icModeProto).
	// Layout: [31:30]=11, [29:28]=way0 fail count, [27:26]=way1 fail count,
	// [25:24]=low-prio/overflow downgrade pressure, [23]=reserved,
	// [22:18]=indexSlot1, [17:13]=indexSlot0, [12]=toggle,
	// [11:6]=mtSlot1, [5:0]=mtSlot0.
	icProtoIdx0Shift            = 13
	icProtoIdx1Shift            = 18
	icProtoIdxMask       uint32 = 0x1f // 5 bits: 0..31 ("__index" slot in metatable shape)
	icProtoLowEvictShift        = 24
	icProtoLowEvictMask  uint32 = 3 << icProtoLowEvictShift // [25:24]: 2-bit unrelated missing/overflow counter
	icProtoLowEvictStep  uint32 = 1 << icProtoLowEvictShift
	icProtoWay1FailShift        = 26
	icProtoWay1FailMask  uint32 = 3 << icProtoWay1FailShift // [27:26]: 2-bit way 1 validation failure counter
	icProtoWay1FailStep  uint32 = 1 << icProtoWay1FailShift
	icProtoWay0FailShift        = 28
	icProtoWay0FailMask  uint32 = 3 << icProtoWay0FailShift // [29:28]: 2-bit way 0 validation failure counter
	icProtoWay0FailStep  uint32 = 1 << icProtoWay0FailShift

	icColdWarmupThreshold uint8 = 4   // defer private IC alloc on cold missing/transition/proto misses
	gksRelearnInterval    uint8 = 16  // hop-2 mismatch interval for fast re-learning (power of two)
	gksRelearnMask        uint8 = gksRelearnInterval - 1
	gksDemoteThreshold    uint8 = 144 // cumulative hop-2 mismatches before monotonic 1-hop demotion
)

type fieldIC struct {
	protoID uint64
	a       uint64 // Dict/StableSlot/GKS: env.icID (or tb.icID); Shape: shapeID[0]; Transition: fromShapeID; Proto: (recvSID0<<32)|mtSID0
	b       uint64 // Dict: tb.ver; StableSlot: 0; GKS 2-hop: mod.icID or mod.shapeID; Shape: shapeID[1]; Transition: toShapeID; Proto: (recvSID1<<32)|mtSID1
	pc      uint32
	data    uint32 // 00: raw Dict slot (<1<<30); 01: Transition (write PCs) or StableSlot/GKS (read PCs: b==0 1-hop, b!=0 2-hop); 10: Shape 2-way; 11: Proto 2-way
}

const fieldICSize = 256
const fieldICMask = fieldICSize - 1

// fieldICTable stores the per-LState 256-entry inline cache alongside 1 byte of
// cold-path per-slot adaptive state (aux) so different IC slots never interfere
// with each other. entries is at offset 0 so hot-path indexing compiles identically
// to a plain array pointer. Both fields are pointer-free (GC noscan).
type fieldICTable struct {
	entries [fieldICSize]fieldIC
	aux     [fieldICSize]uint8 // write/shape PCs: [7:6]=backoff level, [5:0]=miss count; GKS PCs: hop-2 mismatch counter (re-learns at 16..128, monotonically demotes to 1-hop at 144)
}

// emptyFieldIC is a read-only zeroed IC table shared by newly created coroutines
// until their first field/global access lazily allocates a private IC table.
var emptyFieldIC fieldICTable

const (
	iterSecArray uint8 = 0
	iterSecHash  uint8 = 1
	iterSecShape uint8 = 2
)

type iterCursor struct {
	tbID   uint64
	ver    uint64
	regIdx int
	idx    int
	sec    uint8
}

type LState struct {
	G       *Global
	Parent  *LState
	Env     *LTable
	Panic   func(*LState)
	Dead    bool
	Options Options

	stop         int32
	reg          *registry
	stack        *callFrameStack
	currentFrame *callFrame
	wrapped      bool
	hasErrorFunc bool
	icWarmup     uint8
	uvcache      *Upvalue
	pcallDepth   int
	cCallDepth   int
	ctx          context.Context
	ctxCancelFn  context.CancelFunc
	ic           *fieldICTable
	iterCache    [4]iterCursor
	nextTableID  uint64
	maxTableID   uint64
}

func (ls *LState) String() string   { return fmt.Sprintf("thread: %p", ls) }
func (ls *LState) Type() LValueType { return LTThread }

type LUserData struct {
	Value     interface{}
	Env       *LTable
	Metatable LValue
}

func (ud *LUserData) String() string   { return fmt.Sprintf("userdata: %p", ud) }
func (ud *LUserData) Type() LValueType { return LTUserData }

type LChannel chan LValue

func (ch LChannel) String() string   { return fmt.Sprintf("channel: %p", ch) }
func (ch LChannel) Type() LValueType { return LTChannel }
