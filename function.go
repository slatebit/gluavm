package lua

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	VarArgHasArg   uint8 = 1
	VarArgIsVarArg uint8 = 2
	VarArgNeedsArg uint8 = 4
)

type DbgLocalInfo struct {
	Name    string
	StartPc int
	EndPc   int
}

type DbgCall struct {
	Name string
	Pc   int
}

// FunctionProto holds compiled Lua bytecode and constant metadata.
// Compiled prototypes are immutable once published and may be shared across
// independent LStates. When deserializing via encoding/gob, always decode into
// a fresh zero-value FunctionProto.
type FunctionProto struct {
	SourceName         string
	LineDefined        int
	LastLineDefined    int
	NumUpvalues        uint8
	NumParameters      uint8
	IsVarArg           uint8
	NumUsedRegisters   uint8
	Code               []uint32
	Constants          []LValue
	FunctionPrototypes []*FunctionProto

	DbgSourcePositions []int
	DbgLocals          []*DbgLocalInfo
	DbgCalls           []DbgCall
	DbgUpvalues        []string
	RecordLayouts      []RecordLayout
	RecordInits        []RecordInit

	stringConstants []string
	strConstHashes  []uint32
	numConstants    []LNumber
	kvals           []tvalue
	recordSpecs     []recordSpec
	recordInitSpecs []recordInitSpec
	icID            uint64
	cacheReady      uint32
}

var protoCacheMu sync.Mutex

/* Upvalue {{{ */

type Upvalue struct {
	next   *Upvalue
	reg    *registry
	index  int
	value  tvalue
	closed bool
}

func (uv *Upvalue) valueV() tvalue {
	if uv.closed || uv.reg == nil {
		return uv.value
	}
	return uv.reg.array[uv.index]
}

func (uv *Upvalue) setValueV(value tvalue) {
	if uv.closed || uv.reg == nil {
		uv.value = value
	} else {
		uv.reg.SetV(uv.index, value)
	}
}

func (uv *Upvalue) Value() LValue {
	return valToLValue(uv.valueV())
}

func (uv *Upvalue) SetValue(value LValue) {
	uv.setValueV(valFromLValue(value))
}

func (uv *Upvalue) Close() {
	value := uv.valueV()
	uv.closed = true
	uv.value = value
	uv.reg = nil
}

func (uv *Upvalue) IsClosed() bool {
	return uv.closed || uv.reg == nil
}

func UpvalueIndex(i int) int {
	return GlobalsIndex - i
}

/* }}} */

/* FunctionProto {{{ */

func newFunctionProto(name string) *FunctionProto {
	return &FunctionProto{
		SourceName:         name,
		LineDefined:        0,
		LastLineDefined:    0,
		NumUpvalues:        0,
		NumParameters:      0,
		IsVarArg:           0,
		NumUsedRegisters:   2,
		Code:               make([]uint32, 0, 128),
		Constants:          make([]LValue, 0, 32),
		FunctionPrototypes: make([]*FunctionProto, 0, 16),

		DbgSourcePositions: make([]int, 0, 128),
		DbgLocals:          make([]*DbgLocalInfo, 0, 16),
		DbgCalls:           make([]DbgCall, 0, 128),
		DbgUpvalues:        make([]string, 0, 16),

		stringConstants: make([]string, 0, 32),
		strConstHashes:  make([]uint32, 0, 32),
		numConstants:    make([]LNumber, 0, 32),
		kvals:           make([]tvalue, 0, 32),
	}
}

func (fp *FunctionProto) ensureConstCache() {
	if fp == nil || atomic.LoadUint32(&fp.cacheReady) != 0 {
		return
	}
	fp.initConstCacheSlow()
}

func (fp *FunctionProto) seedShapeInternerLocked(intern *shapeInterner) {
	if fp == nil {
		return
	}
	if atomic.LoadUint32(&fp.cacheReady) != 0 {
		for i := range fp.recordSpecs {
			intern.registerExisting(fp.recordSpecs[i].shape)
		}
	}
	for _, child := range fp.FunctionPrototypes {
		child.seedShapeInternerLocked(intern)
	}
}

func (fp *FunctionProto) initConstCacheSlow() {
	protoCacheMu.Lock()
	defer protoCacheMu.Unlock()
	if atomic.LoadUint32(&fp.cacheReady) != 0 {
		return
	}
	var intern shapeInterner
	// Seed with any already-published child shapes so uninitialized nodes in the
	// tree reuse them. Full compilation and first-time root gob init share shapes
	// across the entire tree; independently pre-initialized child subtrees retain
	// their already-published shapeIDs.
	fp.seedShapeInternerLocked(&intern)
	fp.initConstCacheLocked(&intern)
}

func (fp *FunctionProto) initConstCacheLocked(intern *shapeInterner) {
	if fp == nil || atomic.LoadUint32(&fp.cacheReady) != 0 {
		return
	}
	for _, child := range fp.FunctionPrototypes {
		child.initConstCacheLocked(intern)
	}
	n := len(fp.Constants)
	if len(fp.kvals) != n {
		sc := make([]string, n)
		sh := make([]uint32, n)
		nc := make([]LNumber, n)
		kv := make([]tvalue, n)
		for i, clv := range fp.Constants {
			kv[i] = valFromLValue(clv)
			switch v := clv.(type) {
			case LString:
				s := string(v)
				sc[i] = s
				sh[i] = hashString(s)
			case LNumber:
				nc[i] = kv[i].number()
			}
		}
		fp.stringConstants = sc
		fp.strConstHashes = sh
		fp.numConstants = nc
		fp.kvals = kv
	}
	if len(fp.RecordLayouts) > 0 && len(fp.recordSpecs) != len(fp.RecordLayouts) {
		fp.initRecordSpecs(intern)
	}
	if len(fp.RecordInits) > 0 && len(fp.recordInitSpecs) != len(fp.RecordInits) {
		fp.initRecordInits()
	}
	fp.validateRecordInitsCode()
	if fp.icID == 0 {
		fp.icID = atomic.AddUint64(&globalProtoICID, 1)
	}
	atomic.StoreUint32(&fp.cacheReady, 1)
}

func (fp *FunctionProto) String() string {
	return fp.str(1, 0)
}

func (fp *FunctionProto) str(level int, count int) string {
	indent := strings.Repeat("  ", level-1)
	buf := []string{}
	buf = append(buf, fmt.Sprintf("%v; function [%v] definition (level %v)\n",
		indent, count, level))
	buf = append(buf, fmt.Sprintf("%v; %v upvalues, %v params, %v stacks\n",
		indent, fp.NumUpvalues, fp.NumParameters, fp.NumUsedRegisters))
	for reg, linfo := range fp.DbgLocals {
		buf = append(buf, fmt.Sprintf("%v.local %v ; %v\n", indent, linfo.Name, reg))
	}
	for reg, upvalue := range fp.DbgUpvalues {
		buf = append(buf, fmt.Sprintf("%v.upvalue %v ; %v\n", indent, upvalue, reg))
	}
	for reg, conzt := range fp.Constants {
		buf = append(buf, fmt.Sprintf("%v.const %v ; %v\n", indent, conzt.String(), reg))
	}
	buf = append(buf, "\n")

	protono := 0
	for no, code := range fp.Code {
		inst := opGetOpCode(code)
		if inst == OP_CLOSURE {
			buf = append(buf, "\n")
			buf = append(buf, fp.FunctionPrototypes[protono].str(level+1, protono))
			buf = append(buf, "\n")
			protono++
		}
		buf = append(buf, fmt.Sprintf("%v[%03d] %v (line:%v)\n",
			indent, no+1, opToString(code), fp.DbgSourcePositions[no]))

	}
	buf = append(buf, fmt.Sprintf("%v; end of function\n", indent))
	return strings.Join(buf, "")
}

/* }}} */

/* LFunction {{{ */

func newLFunctionL(proto *FunctionProto, env *LTable, nupvalue int) *LFunction {
	return &LFunction{
		IsG: false,
		Env: env,

		Proto:     proto,
		GFunction: nil,
		Upvalues:  make([]*Upvalue, nupvalue),
	}
}

func newLFunctionG(gfunc LGFunction, env *LTable, nupvalue int) *LFunction {
	return &LFunction{
		IsG: true,
		Env: env,

		Proto:     nil,
		GFunction: gfunc,
		Upvalues:  make([]*Upvalue, nupvalue),
	}
}

func (fn *LFunction) LocalName(regno, pc int) (string, bool) {
	if fn.IsG {
		return "", false
	}
	p := fn.Proto
	for i := 0; i < len(p.DbgLocals) && p.DbgLocals[i].StartPc < pc; i++ {
		if pc < p.DbgLocals[i].EndPc {
			regno--
			if regno == 0 {
				return p.DbgLocals[i].Name, true
			}
		}
	}
	return "", false
}

/* }}} */
