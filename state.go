package lua

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/slatebit/gluavm/parse"
)

const MultRet = -1
const RegistryIndex = -10000
const EnvironIndex = -10001
const GlobalsIndex = -10002

/* ApiError {{{ */

type ApiError struct {
	Type       ApiErrorType
	Object     LValue
	StackTrace string
	// Underlying error. This attribute is set only if the Type is ApiErrorFile or ApiErrorSyntax
	Cause error
}

func newApiError(code ApiErrorType, object LValue) *ApiError {
	return &ApiError{code, object, "", nil}
}

func newApiErrorS(code ApiErrorType, message string) *ApiError {
	return newApiError(code, LString(message))
}

func newApiErrorE(code ApiErrorType, err error) *ApiError {
	return &ApiError{code, LString(err.Error()), "", err}
}

func (e *ApiError) Error() string {
	if len(e.StackTrace) > 0 {
		return fmt.Sprintf("%s\n%s", e.Object.String(), e.StackTrace)
	}
	return e.Object.String()
}

type ApiErrorType int

const (
	ApiErrorSyntax ApiErrorType = iota
	ApiErrorFile
	ApiErrorRun
	ApiErrorError
	ApiErrorPanic
)

/* }}} */

/* ResumeState {{{ */

type ResumeState int

const (
	ResumeOK ResumeState = iota
	ResumeYield
	ResumeError
)

/* }}} */

/* P {{{ */

type P struct {
	Fn      LValue
	NRet    int
	Protect bool
	Handler *LFunction
}

/* }}} */

/* Options {{{ */

// Options is a configuration that is used to create a new LState.
type Options struct {
	// Call stack size. This defaults to `lua.CallStackSize`.
	// Child threads created by NewThread start with a compact auto-growing call stack capped at this limit.
	CallStackSize int
	// Data stack size. This defaults to `lua.RegistrySize`.
	// Child threads created by NewThread start with a compact auto-growing registry capped at max(RegistrySize, RegistryMaxSize).
	RegistrySize int
	// Allow the registry to grow from the registry size specified up to a value of RegistryMaxSize. A value of 0
	// indicates no growth is permitted beyond RegistrySize. The registry will not shrink again after any growth.
	RegistryMaxSize int
	// If growth is enabled, step up by an additional `RegistryGrowStep` each time to avoid having to resize too often.
	// This defaults to `lua.RegistryGrowStep`.
	RegistryGrowStep int
	// Controls whether or not libraries are opened by default
	SkipOpenLibs bool
	// Tells whether a Go stacktrace should be included in a Lua stacktrace when panics occur.
	IncludeGoStackTrace bool
	// If `MinimizeStackMemory` is set, the main thread call stack will be automatically grown or shrank up to a limit of
	// `CallStackSize` in order to minimize memory usage. This does incur a slight performance penalty.
	MinimizeStackMemory bool
}

/* }}} */

/* Debug {{{ */

type Debug struct {
	frame           *callFrame
	frameIdx        int
	hasFrame        bool
	Name            string
	What            string
	Source          string
	CurrentLine     int
	NUpvalues       int
	LineDefined     int
	LastLineDefined int
}

/* }}} */

/* callFrame {{{ */

type callFrame struct {
	Idx        int
	Fn         *LFunction
	Parent     *callFrame
	Pc         int
	Base       int
	LocalBase  int
	ReturnBase int
	NArgs      int
	NRet       int
	TailCall   int
}

const FramesPerSegment = 8

type callFrameStack struct {
	array    []callFrame
	sp       int
	maxSize  int
	autoGrow bool
}

func newFixedCallFrameStack(size int) *callFrameStack {
	return &callFrameStack{
		array:    make([]callFrame, size),
		sp:       0,
		maxSize:  size,
		autoGrow: false,
	}
}

func newAutoGrowingCallFrameStack(maxSize int) *callFrameStack {
	initSize := FramesPerSegment
	if maxSize < initSize {
		initSize = maxSize
	}
	if initSize < 1 {
		initSize = 1
	}
	return &callFrameStack{
		array:    make([]callFrame, initSize),
		sp:       0,
		maxSize:  maxSize,
		autoGrow: true,
	}
}

func (cs *callFrameStack) IsEmpty() bool { return cs.sp == 0 }

func (cs *callFrameStack) IsFull() bool { return cs.sp >= cs.maxSize }

func (cs *callFrameStack) Clear() {
	cs.SetSp(0)
}

func (cs *callFrameStack) grow() {
	if cs.sp >= cs.maxSize {
		panic("lua callstack overflow")
	}
	newLen := len(cs.array) * 2
	if newLen < FramesPerSegment {
		newLen = FramesPerSegment
	}
	if newLen > cs.maxSize {
		newLen = cs.maxSize
	}
	newArr := make([]callFrame, newLen)
	oldArr := cs.array
	copy(newArr, oldArr[:cs.sp])
	for i := 0; i < cs.sp; i++ {
		oldArr[i].Fn = nil
		oldArr[i].Parent = nil
	}
	if cs.sp > 0 {
		newArr[0].Parent = nil
		for i := 1; i < cs.sp; i++ {
			newArr[i].Parent = &newArr[i-1]
		}
	}
	cs.array = newArr
}

func (cs *callFrameStack) shrink() {
	newLen := len(cs.array) / 2
	for newLen > FramesPerSegment && cs.sp <= newLen/4 {
		newLen /= 2
	}
	if newLen < FramesPerSegment {
		newLen = FramesPerSegment
	}
	newArr := make([]callFrame, newLen)
	oldArr := cs.array
	copy(newArr, oldArr[:cs.sp])
	for i := 0; i < cs.sp; i++ {
		oldArr[i].Fn = nil
		oldArr[i].Parent = nil
	}
	if cs.sp > 0 {
		newArr[0].Parent = nil
		for i := 1; i < cs.sp; i++ {
			newArr[i].Parent = &newArr[i-1]
		}
	}
	cs.array = newArr
}

func (cs *callFrameStack) Push(v callFrame) {
	if cs.sp >= len(cs.array) {
		cs.grow()
		if cs.sp > 0 {
			v.Parent = &cs.array[cs.sp-1]
		}
	}
	cs.array[cs.sp] = v
	cs.array[cs.sp].Idx = cs.sp
	cs.sp++
}

func (cs *callFrameStack) Sp() int {
	return cs.sp
}

func (cs *callFrameStack) SetSp(sp int) {
	oldSp := cs.sp
	cs.sp = sp
	if cs.autoGrow && len(cs.array) > FramesPerSegment*2 && cs.sp <= len(cs.array)/4 {
		cs.shrink()
		return
	}
	for i := sp; i < oldSp && i < len(cs.array); i++ {
		cs.array[i].Fn = nil
		cs.array[i].Parent = nil
	}
}

func (cs *callFrameStack) clearUnused() {
	for i := cs.sp; i < len(cs.array); i++ {
		cs.array[i].Fn = nil
		cs.array[i].Parent = nil
	}
}

func (cs *callFrameStack) Last() *callFrame {
	if cs.sp == 0 {
		return nil
	}
	return &cs.array[cs.sp-1]
}

func (cs *callFrameStack) At(sp int) *callFrame {
	return &cs.array[sp]
}

func (cs *callFrameStack) Pop() *callFrame {
	cs.sp--
	return &cs.array[cs.sp]
}

func (cs *callFrameStack) FreeAll() {
	cs.array = nil
	cs.sp = 0
}

/* }}} */

/* registry {{{ */

const threadInitRegistrySize = 64

type registryHandler interface {
	registryOverflow()
}
type registry struct {
	array    []tvalue
	top      int
	growBy   int
	maxSize  int
	handler  registryHandler
	autoGrow bool
}

func newRegistry(handler registryHandler, initialSize int, growBy int, maxSize int) *registry {
	arr := make([]tvalue, initialSize)
	for i := range arr {
		arr[i] = valNil
	}
	return &registry{
		array:    arr,
		top:      0,
		growBy:   growBy,
		maxSize:  maxSize,
		handler:  handler,
		autoGrow: false,
	}
}

func newThreadRegistry(handler registryHandler, options Options) *registry {
	maxSize := options.RegistryMaxSize
	if maxSize < options.RegistrySize {
		maxSize = options.RegistrySize
	}
	initSize := threadInitRegistrySize
	if initSize > maxSize {
		initSize = maxSize
	}
	growBy := options.RegistryGrowStep
	if growBy < 1 {
		growBy = RegistryGrowStep
	}
	arr := make([]tvalue, initSize)
	for i := range arr {
		arr[i] = valNil
	}
	return &registry{
		array:    arr,
		top:      0,
		growBy:   growBy,
		maxSize:  maxSize,
		handler:  handler,
		autoGrow: true,
	}
}

func (rg *registry) checkSize(requiredSize int) {
	if requiredSize > cap(rg.array) {
		rg.resize(requiredSize)
	}
}

func (rg *registry) resize(requiredSize int) {
	if requiredSize < 0 || requiredSize > rg.maxSize {
		rg.handler.registryOverflow()
		return
	}
	newSize := requiredSize
	if rg.growBy > 0 {
		if rg.growBy >= rg.maxSize-requiredSize {
			newSize = rg.maxSize
		} else {
			newSize = requiredSize + rg.growBy
		}
	}
	if rg.autoGrow {
		var dbl int
		if cap(rg.array) >= rg.maxSize/2 {
			dbl = rg.maxSize
		} else {
			dbl = cap(rg.array) * 2
		}
		if dbl > newSize {
			newSize = dbl
		}
	}
	rg.forceResize(newSize)
}

func (rg *registry) forceResize(newSize int) {
	newSlice := make([]tvalue, newSize)
	copy(newSlice, rg.array[:rg.top])
	for i := rg.top; i < newSize; i++ {
		newSlice[i] = valNil
	}
	rg.array = newSlice
}

func (rg *registry) SetTop(topi int) {
	if topi > cap(rg.array) {
		rg.resize(topi)
	}
	oldtopi := rg.top
	rg.top = topi
	if rg.top < oldtopi {
		arr := rg.array
		for i := rg.top; i < oldtopi; i++ {
			setSlotNil(&arr[i])
		}
	}
}

func (rg *registry) Top() int {
	return rg.top
}

func (rg *registry) PushV(v tvalue) {
	newSize := rg.top + 1
	if newSize > cap(rg.array) {
		rg.resize(newSize)
	}
	rg.array[rg.top] = v
	rg.top++
}

func (rg *registry) PopV() tvalue {
	rg.top--
	v := rg.array[rg.top]
	setSlotNil(&rg.array[rg.top])
	return v
}

func (rg *registry) GetV(reg int) tvalue {
	return rg.array[reg]
}

func (rg *registry) SetV(regi int, vali tvalue) {
	newSize := regi + 1
	if newSize > cap(rg.array) {
		rg.resize(newSize)
	}
	rg.array[regi] = vali
	if regi >= rg.top {
		rg.top = regi + 1
	}
}

func (rg *registry) SetNumberV(regi int, vali LNumber) {
	newSize := regi + 1
	if newSize > cap(rg.array) {
		rg.resize(newSize)
	}
	rg.array[regi] = valNumberSafe(vali)
	if regi >= rg.top {
		rg.top = regi + 1
	}
}

func (rg *registry) InsertV(value tvalue, reg int) {
	top := rg.top
	if reg >= top {
		rg.SetV(reg, value)
		return
	}
	if top+1 > cap(rg.array) {
		rg.resize(top + 1)
	}
	copy(rg.array[reg+1:top+1], rg.array[reg:top])
	rg.array[reg] = value
	rg.top = top + 1
}

func (rg *registry) Push(v LValue) {
	rg.PushV(valFromLValue(v))
}

func (rg *registry) Pop() LValue {
	return valToLValue(rg.PopV())
}

func (rg *registry) Get(reg int) LValue {
	return valToLValue(rg.array[reg])
}

func (rg *registry) CopyRange(regv, start, limit, n int) {
	newSize := regv + n
	if newSize > cap(rg.array) {
		rg.resize(newSize)
	}
	if limit == -1 || limit > rg.top {
		limit = rg.top
	}
	arr := rg.array
	if n >= 16 && start >= regv && regv >= 0 && n <= limit-start {
		copy(arr[regv:newSize], arr[start:start+n])
	} else {
		for i := 0; i < n; i++ {
			srcIdx := start + i
			if srcIdx >= limit || srcIdx < 0 {
				setSlotNil(&arr[regv+i])
			} else {
				arr[regv+i] = arr[srcIdx]
			}
		}
	}
	oldtop := rg.top
	rg.top = regv + n
	if rg.top < oldtop {
		for i := rg.top; i < oldtop; i++ {
			setSlotNil(&arr[i])
		}
	}
}

func (rg *registry) FillNil(regm, n int) {
	newSize := regm + n
	if newSize > cap(rg.array) {
		rg.resize(newSize)
	}
	arr := rg.array
	for i := 0; i < n; i++ {
		setSlotNil(&arr[regm+i])
	}
	oldtop := rg.top
	rg.top = regm + n
	if rg.top < oldtop {
		for i := rg.top; i < oldtop; i++ {
			setSlotNil(&arr[i])
		}
	}
}

func (rg *registry) Insert(value LValue, reg int) {
	rg.InsertV(valFromLValue(value), reg)
}

func (rg *registry) Set(regi int, vali LValue) {
	rg.SetV(regi, valFromLValue(vali))
}

func (rg *registry) SetNumber(regi int, vali LNumber) {
	rg.SetNumberV(regi, vali)
}

func (rg *registry) IsFull() bool {
	return rg.top >= cap(rg.array)
}

/* }}} */

/* Global {{{ */

func newGlobal() *Global {
	return &Global{
		MainThread: nil,
		Registry:   newLTable(0, 32),
		Global:     newLTable(0, 64),
		builtinMts: [9]LValue{LNil, LNil, LNil, LNil, LNil, LNil, LNil, LNil, LNil},
		tempFiles:  nil,
	}
}

/* }}} */

/* package local methods {{{ */

func panicWithTraceback(L *LState) {
	err := newApiError(ApiErrorRun, L.Get(-1))
	err.StackTrace = L.stackTrace(0)
	panic(err)
}

func panicWithoutTraceback(L *LState) {
	err := newApiError(ApiErrorRun, L.Get(-1))
	panic(err)
}

func newLState(options Options) *LState {
	ls := &LState{
		G:       newGlobal(),
		Parent:  nil,
		Panic:   panicWithTraceback,
		Dead:    false,
		Options: options,

		stop:         0,
		currentFrame: nil,
		wrapped:      false,
		uvcache:      nil,
		hasErrorFunc: false,
		ctx:          nil,
		ic:           &emptyFieldIC,
	}
	if options.MinimizeStackMemory {
		ls.stack = newAutoGrowingCallFrameStack(options.CallStackSize)
	} else {
		ls.stack = newFixedCallFrameStack(options.CallStackSize)
	}
	ls.reg = newRegistry(ls, options.RegistrySize, options.RegistryGrowStep, options.RegistryMaxSize)
	ls.Env = ls.G.Global
	ls.G.MainThread = ls
	ls.G.CurrentThread = ls
	return ls
}

func (ls *LState) printReg() {
	println("-------------------------")
	println("thread:", ls)
	println("top:", ls.reg.Top())
	if ls.currentFrame != nil {
		println("function base:", ls.currentFrame.Base)
		println("return base:", ls.currentFrame.ReturnBase)
	} else {
		println("(vm not started)")
	}
	println("local base:", ls.currentLocalBase())
	for i := 0; i < ls.reg.Top(); i++ {
		println(i, ls.reg.Get(i).String())
	}
	println("-------------------------")
}

func (ls *LState) printCallStack() {
	println("-------------------------")
	for i := 0; i < ls.stack.Sp(); i++ {
		print(i)
		print(" ")
		frame := ls.stack.At(i)
		if frame == nil {
			break
		}
		if frame.Fn.IsG {
			println("IsG:", true, "Frame:", frame, "Fn:", frame.Fn)
		} else {
			println("IsG:", false, "Frame:", frame, "Fn:", frame.Fn, "pc:", frame.Pc)
		}
	}
	println("-------------------------")
}

func (ls *LState) raiseError(level int, format string, args ...interface{}) {
	if ls.pcallDepth == 0 {
		ls.closeUpvalues(0)
	}
	message := format
	if len(args) > 0 {
		message = fmt.Sprintf(format, args...)
	}
	if level > 0 {
		message = fmt.Sprintf("%v %v", ls.where(level-1, true), message)
	}
	if ls.reg.IsFull() {
		// if the registry is full then it won't be possible to push a value, in this case, force a larger size
		ls.reg.forceResize(ls.reg.Top() + 1)
	}
	ls.reg.Push(LString(message))
	ls.Panic(ls)
}

func (ls *LState) findLocal(frame *callFrame, no int) string {
	if no < 1 || frame == nil || frame.Fn == nil {
		return ""
	}
	fn := frame.Fn
	if !fn.IsG {
		if name, ok := fn.LocalName(no, frame.Pc-1); ok {
			return name
		}
	}
	var top int
	if ls.currentFrame == frame {
		top = ls.reg.Top()
	} else if frame.Idx+1 < ls.stack.Sp() {
		top = ls.stack.At(frame.Idx + 1).Base
	} else {
		return ""
	}
	if top-frame.LocalBase >= no {
		return "(*temporary)"
	}
	return ""
}

func (g *Global) getBuiltinMt(typ LValueType) LValue {
	if uint(typ) < uint(len(g.builtinMts)) {
		return g.builtinMts[typ]
	}
	if g.extMts != nil {
		if mt, ok := g.extMts[typ]; ok {
			return mt
		}
	}
	return LNil
}

func (g *Global) setBuiltinMt(typ LValueType, mt LValue) {
	if uint(typ) < uint(len(g.builtinMts)) {
		g.builtinMts[typ] = mt
		return
	}
	if g.extMts == nil {
		g.extMts = make(map[LValueType]LValue)
	}
	g.extMts[typ] = mt
}

func (ls *LState) debugFrame(dbg *Debug) *callFrame {
	if dbg == nil || ls.stack == nil {
		return nil
	}
	if dbg.hasFrame {
		if dbg.frameIdx >= 0 && dbg.frameIdx < ls.stack.sp {
			return &ls.stack.array[dbg.frameIdx]
		}
		return nil
	}
	return dbg.frame
}

func (ls *LState) where(level int, skipg bool) string {
	dbg, ok := ls.GetStack(level)
	if !ok {
		return ""
	}
	cf := ls.debugFrame(dbg)
	proto := cf.Fn.Proto
	sourcename := "[G]"
	if proto != nil {
		sourcename = proto.SourceName
	} else if skipg {
		return ls.where(level+1, skipg)
	}
	line := ""
	if proto != nil {
		if cf.Pc > 0 && cf.Pc <= len(proto.DbgSourcePositions) {
			line = fmt.Sprintf("%v:", proto.DbgSourcePositions[cf.Pc-1])
		} else if len(proto.DbgSourcePositions) > 0 {
			line = fmt.Sprintf("%v:", proto.DbgSourcePositions[0])
		}
	}
	return fmt.Sprintf("%v:%v", sourcename, line)
}

func (ls *LState) stackTrace(level int) string {
	buf := []string{}
	header := "stack traceback:"
	if ls.currentFrame != nil {
		i := 0
		for dbg, ok := ls.GetStack(i); ok; dbg, ok = ls.GetStack(i) {
			cf := ls.debugFrame(dbg)
			if cf == nil {
				break
			}
			buf = append(buf, fmt.Sprintf("\t%v in %v", ls.Where(i), ls.formattedFrameFuncName(cf)))
			if !cf.Fn.IsG && cf.TailCall > 0 {
				for tc := cf.TailCall; tc > 0; tc-- {
					buf = append(buf, "\t(tailcall): ?")
					i++
				}
			}
			i++
		}
	}
	buf = append(buf, fmt.Sprintf("\t%v: %v", "[G]", "?"))
	buf = buf[intMax(0, intMin(level, len(buf))):len(buf)]
	if len(buf) > 20 {
		newbuf := make([]string, 0, 20)
		newbuf = append(newbuf, buf[0:7]...)
		newbuf = append(newbuf, "\t...")
		newbuf = append(newbuf, buf[len(buf)-7:len(buf)]...)
		buf = newbuf
	}
	return fmt.Sprintf("%s\n%s", header, strings.Join(buf, "\n"))
}

func (ls *LState) formattedFrameFuncName(fr *callFrame) string {
	name, ischunk := ls.frameFuncName(fr)
	if ischunk {
		return name
	}
	if len(name) == 0 || (name[0] != '(' && name[0] != '<') {
		return fmt.Sprintf("function '%s'", name)
	}
	return fmt.Sprintf("function %s", name)
}

func (ls *LState) rawFrameFuncName(fr *callFrame) string {
	name, _ := ls.frameFuncName(fr)
	return name
}

func (ls *LState) frameFuncName(fr *callFrame) (string, bool) {
	frame := fr.Parent
	if frame == nil {
		if ls.Parent == nil {
			return "main chunk", true
		} else {
			return "corountine", true
		}
	}
	if !frame.Fn.IsG {
		pc := frame.Pc - 1
		for _, call := range frame.Fn.Proto.DbgCalls {
			if call.Pc == pc {
				name := call.Name
				if (name == "?" || fr.TailCall > 0) && !fr.Fn.IsG {
					name = fmt.Sprintf("<%v:%v>", fr.Fn.Proto.SourceName, fr.Fn.Proto.LineDefined)
				}
				return name, false
			}
		}
	}
	if !fr.Fn.IsG {
		return fmt.Sprintf("<%v:%v>", fr.Fn.Proto.SourceName, fr.Fn.Proto.LineDefined), false
	}
	return "(anonymous)", false
}

func (ls *LState) isStarted() bool {
	return ls.currentFrame != nil
}

func (ls *LState) kill() {
	ls.Dead = true
	if ls.ctxCancelFn != nil {
		ls.ctxCancelFn()
	}
}

func (ls *LState) indexToReg(idx int) int {
	base := ls.currentLocalBase()
	if idx > 0 {
		return base + idx - 1
	} else if idx == 0 {
		return -1
	} else {
		tidx := ls.reg.Top() + idx
		if tidx < base {
			return -1
		}
		return tidx
	}
}

func (ls *LState) currentLocalBase() int {
	base := 0
	if ls.currentFrame != nil {
		base = ls.currentFrame.LocalBase
	}
	return base
}

func (ls *LState) currentEnv() *LTable {
	return ls.Env
	/*
		if ls.currentFrame == nil {
			return ls.Env
		}
		return ls.currentFrame.Fn.Env
	*/
}

func (ls *LState) rkValue(idx int) LValue {
	if (idx & opBitRk) != 0 {
		return ls.currentFrame.Fn.Proto.Constants[idx & ^opBitRk]
	}
	return valToLValue(ls.reg.array[ls.currentFrame.LocalBase+idx])
}

func (ls *LState) rkString(idx int) string {
	if (idx & opBitRk) != 0 {
		return ls.currentFrame.Fn.Proto.stringConstants[idx & ^opBitRk]
	}
	return ls.reg.array[ls.currentFrame.LocalBase+idx].str()
}

// closeUpvalues closes all open upvalues at or above stack slot idx.
// ls.uvcache is kept sorted in descending order of uv.index, so frames without
// open upvalues return in O(1) on the first comparison.
func (ls *LState) closeUpvalues(idx int) { // +inline-start
	for uv := ls.uvcache; uv != nil && uv.index >= idx; uv = ls.uvcache {
		ls.uvcache = uv.next
		uv.next = nil
		uv.Close()
	}
} // +inline-end

func (ls *LState) findUpvalue(idx int) *Upvalue {
	var prev *Upvalue
	var next *Upvalue
	for uv := ls.uvcache; uv != nil; uv = uv.next {
		if uv.index == idx {
			return uv
		}
		if uv.index < idx {
			next = uv
			break
		}
		prev = uv
	}
	uv := &Upvalue{reg: ls.reg, index: idx, closed: false, next: next}
	if prev != nil {
		prev.next = uv
	} else {
		ls.uvcache = uv
	}
	return uv
}

func (ls *LState) metatableV(v tvalue, rawget bool) LValue {
	var metatable LValue = LNil
	if v.isTable() {
		metatable = v.table().Metatable
	} else if v.isUserData() {
		metatable = v.userData().Metatable
	} else {
		metatable = ls.G.getBuiltinMt(v.Type())
	}

	if metatable == nil || metatable == LNil {
		return LNil
	}
	if tb, ok := metatable.(*LTable); ok {
		if tb == nil {
			return LNil
		}
		if !rawget {
			mv := tb.rawGetStringHashV("__metatable", mmHashMt)
			if !mv.isNil() {
				return valToLValue(mv)
			}
		}
	}

	return metatable
}

func (ls *LState) metatable(lvalue LValue, rawget bool) LValue {
	var metatable LValue = LNil
	switch obj := lvalue.(type) {
	case *LTable:
		metatable = obj.Metatable
	case *LUserData:
		metatable = obj.Metatable
	default:
		metatable = ls.G.getBuiltinMt(obj.Type())
	}

	if metatable == nil || metatable == LNil {
		return LNil
	}
	if tb, ok := metatable.(*LTable); ok {
		if tb == nil {
			return LNil
		}
		if !rawget {
			mv := tb.rawGetStringHashV("__metatable", mmHashMt)
			if !mv.isNil() {
				return valToLValue(mv)
			}
		}
	}

	return metatable
}

func (ls *LState) metaOp1(lvalue LValue, event string) LValue {
	if mt := ls.metatable(lvalue, true); mt != LNil {
		if tb, ok := mt.(*LTable); ok && tb != nil {
			return tb.RawGetString(event)
		}
	}
	return LNil
}

func (ls *LState) metaOp1FastV(v tvalue, flag uint8, event string, hash uint32) tvalue {
	if mt := ls.metatableV(v, true); mt != LNil {
		if tb, ok := mt.(*LTable); ok && tb != nil {
			if flag != 0 {
				return tb.fastMetaV(flag, event, hash)
			}
			return tb.rawGetStringHashV(event, hash)
		}
	}
	return valNil
}

func (ls *LState) metaOp2FastV(v1, v2 tvalue, flag uint8, event string, hash uint32) tvalue {
	if mt := ls.metatableV(v1, true); mt != LNil {
		if tb, ok := mt.(*LTable); ok && tb != nil {
			var ret tvalue
			if flag != 0 {
				ret = tb.fastMetaV(flag, event, hash)
			} else {
				ret = tb.rawGetStringHashV(event, hash)
			}
			if !ret.isNil() {
				return ret
			}
		}
	}
	if mt := ls.metatableV(v2, true); mt != LNil {
		if tb, ok := mt.(*LTable); ok && tb != nil {
			if flag != 0 {
				return tb.fastMetaV(flag, event, hash)
			}
			return tb.rawGetStringHashV(event, hash)
		}
	}
	return valNil
}

func (ls *LState) metaCallV(v tvalue) (*LFunction, bool) {
	if v.isFunction() {
		return v.function(), false
	}
	if op := ls.metaOp1FastV(v, mmCall, "__call", mmHashCall); op.isFunction() {
		return op.function(), true
	}
	return nil, false
}

//go:noinline
func (ls *LState) initVarArgFrame(cf *callFrame) {
	proto := cf.Fn.Proto
	nargs := cf.NArgs
	np := int(proto.NumParameters)
	if nargs < np {
		newSize := cf.LocalBase + np
		if ls.reg.top < cf.LocalBase+nargs {
			ls.reg.top = cf.LocalBase + nargs
		}
		if newSize > cap(ls.reg.array) {
			ls.reg.resize(newSize)
		}
		for i := nargs; i < np; i++ {
			setSlotNil(&ls.reg.array[cf.LocalBase+i])
		}
		nargs = np
		ls.reg.SetTop(newSize)
	}
	nvarargs := nargs - np
	if nvarargs < 0 {
		nvarargs = 0
	}

	ls.reg.SetTop(cf.LocalBase + nargs + np)
	for i := 0; i < np; i++ {
		ls.reg.array[cf.LocalBase+nargs+i] = ls.reg.array[cf.LocalBase+i]
		setSlotNil(&ls.reg.array[cf.LocalBase+i])
	}

	if CompatVarArg {
		ls.reg.SetTop(cf.LocalBase + nargs + np + 1)
		if (proto.IsVarArg & VarArgNeedsArg) != 0 {
			argtb := ls.newTable(nvarargs, 0)
			if nvarargs > 0 {
				argtb.flags |= tableFlagExplicitArrayCap
			}
			for i := 0; i < nvarargs; i++ {
				argtb.rawSetIntV(i+1, ls.reg.array[cf.LocalBase+np+i])
			}
			argtb.rawSetStringHashV("n", hashString("n"), valNumber(LNumber(nvarargs)))
			ls.reg.array[cf.LocalBase+nargs+np] = valTable(argtb)
		} else {
			setSlotNil(&ls.reg.array[cf.LocalBase+nargs+np])
		}
	}
	cf.LocalBase += nargs
	maxreg := cf.LocalBase + int(proto.NumUsedRegisters)
	ls.reg.SetTop(maxreg)
}

func (ls *LState) initCallFrame(cf *callFrame) {
	if cf.Fn.IsG {
		ls.reg.SetTop(cf.LocalBase + cf.NArgs)
		return
	}
	proto := cf.Fn.Proto
	if (proto.IsVarArg & VarArgIsVarArg) != 0 {
		ls.initVarArgFrame(cf)
		return
	}
	prevTop := ls.reg.top
	nargs := cf.NArgs
	np := int(proto.NumParameters)
	nregs := int(proto.NumUsedRegisters)
	req := cf.LocalBase + nregs
	if cf.LocalBase+nargs > req {
		req = cf.LocalBase + nargs
	}
	if req > cap(ls.reg.array) {
		if ls.reg.top < cf.LocalBase+nargs {
			ls.reg.top = cf.LocalBase + nargs
		}
		ls.reg.resize(req)
	}
	fillStart := np
	if nargs < np {
		fillStart = nargs
	}
	fillEnd := prevTop
	if cf.LocalBase+nargs > fillEnd {
		fillEnd = cf.LocalBase + nargs
	}
	arr := ls.reg.array
	for i := cf.LocalBase + fillStart; i < fillEnd; i++ {
		setSlotNil(&arr[i])
	}
	ls.reg.top = cf.LocalBase + nregs
}

func (ls *LState) pushCallFrameV(cf callFrame, fn tvalue, meta bool) {
	if meta {
		cf.NArgs++
		ls.reg.InsertV(fn, cf.LocalBase)
	}
	if cf.Fn == nil {
		ls.RaiseError("attempt to call a non-function object")
	}
	if ls.stack.IsFull() {
		ls.RaiseError("stack overflow")
	}
	ls.stack.Push(cf)
	newcf := ls.stack.Last()
	ls.initCallFrame(newcf)
	ls.currentFrame = newcf
}

func (ls *LState) callR(nargs, nret, rbase int) {
	base := ls.reg.top - nargs - 1
	if rbase < 0 {
		rbase = base
	}
	lv := ls.reg.array[base]
	var fn *LFunction
	var meta bool
	if lv.isFunction() {
		fn = lv.function()
	} else {
		fn, meta = ls.metaCallV(lv)
		if meta {
			nargs++
			ls.reg.InsertV(lv, base+1)
		}
	}
	if fn == nil {
		ls.RaiseError("attempt to call a non-function object")
	}
	stack := ls.stack
	if stack.sp >= stack.maxSize {
		ls.RaiseError("stack overflow")
	}
	if stack.sp >= len(stack.array) {
		stack.grow()
		if stack.sp > 0 {
			ls.currentFrame = &stack.array[stack.sp-1]
		}
	}
	newcf := &stack.array[stack.sp]
	newcf.Idx = stack.sp
	newcf.Fn = fn
	newcf.Parent = ls.currentFrame
	newcf.Pc = 0
	newcf.Base = base
	newcf.LocalBase = base + 1
	newcf.ReturnBase = rbase
	newcf.NArgs = nargs
	newcf.NRet = nret
	newcf.TailCall = 0
	stack.sp++
	ls.currentFrame = newcf
	ls.cCallDepth++
	defer func() {
		ls.cCallDepth--
	}()
	if fn.IsG {
		if ctx := ls.ctx; ctx != nil {
			if err := ctx.Err(); err != nil {
				ls.RaiseError(err.Error())
				return
			}
		}
		ls.reg.SetTop(base + 1 + nargs)
		callGFunction(ls, false)
	} else {
		ls.initCallFrame(newcf)
		if ls.G.MainThread == nil {
			ls.G.MainThread = ls
			ls.G.CurrentThread = ls
		}
		mainLoop(ls, stack.sp-1)
	}
	if stack.autoGrow && len(stack.array) > FramesPerSegment*2 && stack.sp <= len(stack.array)/4 {
		stack.shrink()
		ls.currentFrame = stack.Last()
	}
	if nret != MultRet && ls.reg.top != rbase+nret {
		ls.reg.SetTop(rbase + nret)
	}
}

func (ls *LState) getFieldV(obj tvalue, key tvalue) tvalue {
	curobj := obj
	for i := 0; i < MaxTableGetLoop; i++ {
		istable := curobj.isTable()
		if istable {
			tb := curobj.table()
			ret := tb.rawGetV(key)
			if !ret.isNil() || isStandardNoMeta(tb.Metatable) {
				return ret
			}
		}
		metaindex := ls.metaOp1FastV(curobj, mmIndex, "__index", mmHashIndex)
		if metaindex.isNil() {
			if !istable {
				ls.RaiseError("attempt to index a non-table object(%v) with key '%s'", curobj.Type().String(), key.String())
			}
			return valNil
		}
		if metaindex.isFunction() {
			ls.reg.PushV(metaindex)
			ls.reg.PushV(curobj)
			ls.reg.PushV(key)
			ls.Call(2, 1)
			return ls.reg.PopV()
		}
		curobj = metaindex
	}
	ls.RaiseError("too many recursions in gettable")
	return valNil
}

// getFieldMissingV resolves __index for a table whose own lookup for key is already known to be nil.
func (ls *LState) getFieldMissingV(obj tvalue, key tvalue) tvalue {
	curobj := obj
	for i := 0; i < MaxTableGetLoop; i++ {
		istable := true
		if i > 0 {
			istable = curobj.isTable()
			if istable {
				tb := curobj.table()
				ret := tb.rawGetV(key)
				if !ret.isNil() || isStandardNoMeta(tb.Metatable) {
					return ret
				}
			}
		}
		metaindex := ls.metaOp1FastV(curobj, mmIndex, "__index", mmHashIndex)
		if metaindex.isNil() {
			if !istable {
				ls.RaiseError("attempt to index a non-table object(%v) with key '%s'", curobj.Type().String(), key.String())
			}
			return valNil
		}
		if metaindex.isFunction() {
			ls.reg.PushV(metaindex)
			ls.reg.PushV(curobj)
			ls.reg.PushV(key)
			ls.Call(2, 1)
			return ls.reg.PopV()
		}
		curobj = metaindex
	}
	ls.RaiseError("too many recursions in gettable")
	return valNil
}

func (ls *LState) getFieldStringHashV(obj tvalue, key string, hash uint32) tvalue {
	curobj := obj
	for i := 0; i < MaxTableGetLoop; i++ {
		istable := curobj.isTable()
		if istable {
			tb := curobj.table()
			ret := tb.rawGetStringHashV(key, hash)
			if !ret.isNil() || isStandardNoMeta(tb.Metatable) {
				return ret
			}
		}
		metaindex := ls.metaOp1FastV(curobj, mmIndex, "__index", mmHashIndex)
		if metaindex.isNil() {
			if !istable {
				ls.RaiseError("attempt to index a non-table object(%v) with key '%s'", curobj.Type().String(), key)
			}
			return valNil
		}
		if metaindex.isFunction() {
			ls.reg.PushV(metaindex)
			ls.reg.PushV(curobj)
			ls.reg.PushV(valString(key))
			ls.Call(2, 1)
			return ls.reg.PopV()
		}
		curobj = metaindex
	}
	ls.RaiseError("too many recursions in gettable")
	return valNil
}

func (ls *LState) setFieldV(obj tvalue, key tvalue, value tvalue) {
	curobj := obj
	for i := 0; i < MaxTableGetLoop; i++ {
		istable := curobj.isTable()
		if istable {
			tb := curobj.table()
			if isStandardNoMeta(tb.Metatable) || !tb.rawGetV(key).isNil() {
				if key.isNil() {
					ls.RaiseError("table index is nil")
				} else if key.isNumber() && math.IsNaN(float64(key.number())) {
					ls.RaiseError("table index is NaN")
				}
				tb.rawSetV(key, value)
				return
			}
		}
		metaindex := ls.metaOp1FastV(curobj, mmNewIndex, "__newindex", mmHashNewIndex)
		if metaindex.isNil() {
			if !istable {
				ls.RaiseError("attempt to index a non-table object(%v) with key '%s'", curobj.Type().String(), key.String())
			}
			if key.isNil() {
				ls.RaiseError("table index is nil")
			} else if key.isNumber() && math.IsNaN(float64(key.number())) {
				ls.RaiseError("table index is NaN")
			}
			curobj.table().rawSetV(key, value)
			return
		}
		if metaindex.isFunction() {
			ls.reg.PushV(metaindex)
			ls.reg.PushV(curobj)
			ls.reg.PushV(key)
			ls.reg.PushV(value)
			ls.Call(3, 0)
			return
		}
		curobj = metaindex
	}
	ls.RaiseError("too many recursions in settable")
}

func (ls *LState) setFieldStringHashV(obj tvalue, key string, hash uint32, value tvalue) {
	curobj := obj
	for i := 0; i < MaxTableGetLoop; i++ {
		istable := curobj.isTable()
		if istable {
			tb := curobj.table()
			if isStandardNoMeta(tb.Metatable) || !tb.rawGetStringHashV(key, hash).isNil() {
				tb.rawSetStringHashV(key, hash, value)
				return
			}
		}
		metaindex := ls.metaOp1FastV(curobj, mmNewIndex, "__newindex", mmHashNewIndex)
		if metaindex.isNil() {
			if !istable {
				ls.RaiseError("attempt to index a non-table object(%v) with key '%s'", curobj.Type().String(), key)
			}
			curobj.table().rawSetStringHashV(key, hash, value)
			return
		}
		if metaindex.isFunction() {
			ls.reg.PushV(metaindex)
			ls.reg.PushV(curobj)
			ls.reg.PushV(valString(key))
			ls.reg.PushV(value)
			ls.Call(3, 0)
			return
		}
		curobj = metaindex
	}
	ls.RaiseError("too many recursions in settable")
}

func (ls *LState) getField(obj LValue, key LValue) LValue {
	return valToLValue(ls.getFieldV(valFromLValue(obj), valFromLValue(key)))
}

func (ls *LState) getFieldString(obj LValue, key string) LValue {
	return valToLValue(ls.getFieldStringHashV(valFromLValue(obj), key, hashString(key)))
}

func (ls *LState) setField(obj LValue, key LValue, value LValue) {
	ls.setFieldV(valFromLValue(obj), valFromLValue(key), valFromLValue(value))
}

func (ls *LState) setFieldString(obj LValue, key string, value LValue) {
	ls.setFieldStringHashV(valFromLValue(obj), key, hashString(key), valFromLValue(value))
}

/* }}} */

/* api methods {{{ */

func NewState(opts ...Options) *LState {
	var ls *LState
	if len(opts) == 0 {
		ls = newLState(Options{
			CallStackSize: CallStackSize,
			RegistrySize:  RegistrySize,
		})
		ls.OpenLibs()
	} else {
		if opts[0].CallStackSize < 1 {
			opts[0].CallStackSize = CallStackSize
		}
		if opts[0].RegistrySize < 128 {
			opts[0].RegistrySize = RegistrySize
		}
		if opts[0].RegistryMaxSize < opts[0].RegistrySize {
			opts[0].RegistryMaxSize = 0 // disable growth if max size is smaller than initial size
		} else {
			// if growth enabled, grow step is set
			if opts[0].RegistryGrowStep < 1 {
				opts[0].RegistryGrowStep = RegistryGrowStep
			}
		}
		ls = newLState(opts[0])
		if !opts[0].SkipOpenLibs {
			ls.OpenLibs()
		}
	}
	return ls
}

func (ls *LState) IsClosed() bool {
	return ls.stack == nil
}

func (ls *LState) Close() {
	if ls.IsClosed() {
		return
	}
	atomic.AddInt32(&ls.stop, 1)
	ls.closeUpvalues(0)
	ls.currentFrame = nil
	if ls.reg != nil {
		ls.reg.SetTop(0)
	}
	ls.kill()
	if ls.G != nil && ls == ls.G.MainThread {
		for _, lf := range ls.G.tempFiles {
			if lf == nil {
				continue
			}
			path := lf.tempPath
			if !lf.closed {
				_, _ = closeFileResources(lf)
			}
			if path != "" {
				_ = os.Remove(path)
			}
		}
		ls.G.tempFiles = nil
	}
	ls.ic = &emptyFieldIC
	ls.stack.FreeAll()
	ls.stack = nil
}

/* registry operations {{{ */

func (ls *LState) GetTop() int {
	return ls.reg.Top() - ls.currentLocalBase()
}

func (ls *LState) SetTop(idx int) {
	base := ls.currentLocalBase()
	newtop := ls.indexToReg(idx) + 1
	if newtop < base {
		ls.reg.SetTop(base)
	} else {
		ls.reg.SetTop(newtop)
	}
}

func (ls *LState) Replace(idx int, value LValue) {
	base := ls.currentLocalBase()
	if idx > 0 {
		reg := base + idx - 1
		if reg < ls.reg.Top() {
			ls.reg.Set(reg, value)
		}
	} else if idx == 0 {
	} else if idx > RegistryIndex {
		if tidx := ls.reg.Top() + idx; tidx >= base {
			ls.reg.Set(tidx, value)
		}
	} else {
		switch idx {
		case RegistryIndex:
			if tb, ok := value.(*LTable); ok {
				ls.G.Registry = tb
			} else {
				ls.RaiseError("registry must be a table(%v)", value.Type().String())
			}
		case EnvironIndex:
			if ls.currentFrame == nil {
				ls.RaiseError("no calling environment")
			}
			if tb, ok := value.(*LTable); ok {
				ls.currentFrame.Fn.Env = tb
			} else {
				ls.RaiseError("environment must be a table(%v)", value.Type().String())
			}
		case GlobalsIndex:
			if tb, ok := value.(*LTable); ok {
				ls.G.Global = tb
			} else {
				ls.RaiseError("_G must be a table(%v)", value.Type().String())
			}
		default:
			fn := ls.currentFrame.Fn
			index := GlobalsIndex - idx - 1
			if index < len(fn.Upvalues) {
				fn.Upvalues[index].SetValue(value)
			}
		}
	}
}

func (ls *LState) getV(idx int) tvalue {
	base := ls.currentLocalBase()
	if idx > 0 {
		reg := base + idx - 1
		if reg < ls.reg.top {
			return ls.reg.array[reg]
		}
		return valNil
	} else if idx == 0 {
		return valNil
	} else if idx > RegistryIndex {
		tidx := ls.reg.top + idx
		if tidx < base {
			return valNil
		}
		return ls.reg.array[tidx]
	}
	switch idx {
	case RegistryIndex:
		return valTable(ls.G.Registry)
	case EnvironIndex:
		if ls.currentFrame == nil {
			return valTable(ls.Env)
		}
		return valTable(ls.currentFrame.Fn.Env)
	case GlobalsIndex:
		return valTable(ls.G.Global)
	default:
		fn := ls.currentFrame.Fn
		index := GlobalsIndex - idx - 1
		if index < len(fn.Upvalues) {
			return fn.Upvalues[index].valueV()
		}
		return valNil
	}
}

func (ls *LState) Get(idx int) LValue {
	return valToLValue(ls.getV(idx))
}

func (ls *LState) Push(value LValue) {
	ls.reg.PushV(valFromLValue(value))
}

// Unboxed fast-path Go APIs for zero-allocation Go<->Lua exchange.

func (ls *LState) PushNumber(n LNumber) {
	ls.reg.PushV(valNumberSafe(n))
}

func (ls *LState) PushString(s string) {
	ls.reg.PushV(valString(s))
}

func (ls *LState) PushBool(b bool) {
	ls.reg.PushV(valBool(b))
}

func (ls *LState) PushNil() {
	ls.reg.PushV(valNil)
}

func (ls *LState) GetNumber(idx int) (LNumber, bool) {
	v := ls.getV(idx)
	if v.isNumber() {
		return v.number(), true
	}
	return 0, false
}

func (ls *LState) GetString(idx int) (string, bool) {
	v := ls.getV(idx)
	if v.isString() {
		return v.str(), true
	}
	return "", false
}

func (ls *LState) GetBool(idx int) (bool, bool) {
	v := ls.getV(idx)
	if v.ptr == nil && (v.bits == tagFalse || v.bits == tagTrue) {
		return v.bits == tagTrue, true
	}
	return false, false
}

func (ls *LState) GetType(idx int) LValueType {
	return ls.getV(idx).Type()
}

func (ls *LState) Pop(n int) {
	for i := 0; i < n; i++ {
		if ls.GetTop() == 0 {
			ls.RaiseError("register underflow")
		}
		ls.reg.PopV()
	}
}

func (ls *LState) Insert(value LValue, index int) {
	v := valFromLValue(value)
	reg := ls.indexToReg(index)
	top := ls.reg.Top()
	if reg >= top {
		ls.reg.SetV(reg, v)
		return
	}
	if reg <= ls.currentLocalBase() {
		reg = ls.currentLocalBase()
	}
	top--
	for ; top >= reg; top-- {
		ls.reg.SetV(top+1, ls.reg.array[top])
	}
	ls.reg.SetV(reg, v)
}

func (ls *LState) Remove(index int) {
	reg := ls.indexToReg(index)
	top := ls.reg.Top()
	switch {
	case reg >= top:
		return
	case reg < ls.currentLocalBase():
		return
	case reg == top-1:
		ls.Pop(1)
		return
	}
	for i := reg; i < top-1; i++ {
		ls.reg.SetV(i, ls.reg.array[i+1])
	}
	ls.reg.SetTop(top - 1)
}

/* }}} */

/* object allocation {{{ */

func (ls *LState) nextTableICID() uint64 {
	if ls.nextTableID >= ls.maxTableID {
		end := atomic.AddUint64(&globalTableICID, 4096)
		ls.nextTableID = end - 4096
		ls.maxTableID = end
	}
	ls.nextTableID++
	return ls.nextTableID
}

func (ls *LState) newTable(acap, hcap int) *LTable {
	return newLTableWithID(acap, hcap, ls.nextTableICID())
}

func (ls *LState) NewTable() *LTable {
	return ls.newTable(defaultArrayCap, defaultHashCap)
}

func (ls *LState) CreateTable(acap, hcap int) *LTable {
	tb := ls.newTable(acap, hcap)
	if acap > 0 {
		tb.flags |= tableFlagExplicitArrayCap
	}
	return tb
}

// NewThread returns a new LState that shares with the original state all global objects.
// If the original state has context.Context, the new state has a new child context of the original state and this function returns its cancel function.
func (ls *LState) NewThread() (*LState, context.CancelFunc) {
	thread := &LState{
		G:       ls.G,
		Parent:  nil,
		Env:     ls.Env,
		Panic:   panicWithTraceback,
		Dead:    false,
		Options: ls.Options,

		stop:         0,
		currentFrame: nil,
		wrapped:      false,
		uvcache:      nil,
		hasErrorFunc: false,
		ctx:          nil,
		ic:           &emptyFieldIC,
	}
	thread.stack = newAutoGrowingCallFrameStack(ls.Options.CallStackSize)
	thread.reg = newThreadRegistry(thread, ls.Options)
	var f context.CancelFunc = nil
	if ls.ctx != nil {
		thread.ctx, f = context.WithCancel(ls.ctx)
		thread.ctxCancelFn = f
	}
	return thread, f
}

// NewFunctionFromProto creates an LFunction bound to the current environment
// from a compiled FunctionProto. When loading gob-deserialized prototypes,
// each gob decode must populate a fresh zero-value FunctionProto.
func (ls *LState) NewFunctionFromProto(proto *FunctionProto) *LFunction {
	proto.ensureConstCache()
	if p := ls.G.shapePool; p != nil {
		p.seedProtoShapes(proto)
	}
	return newLFunctionL(proto, ls.Env, int(proto.NumUpvalues))
}

func (ls *LState) NewUserData() *LUserData {
	return &LUserData{
		Env:       ls.currentEnv(),
		Metatable: LNil,
	}
}

func (ls *LState) NewFunction(fn LGFunction) *LFunction {
	return newLFunctionG(fn, ls.currentEnv(), 0)
}

func (ls *LState) NewClosure(fn LGFunction, upvalues ...LValue) *LFunction {
	cl := newLFunctionG(fn, ls.currentEnv(), len(upvalues))
	for i, lv := range upvalues {
		cl.Upvalues[i] = &Upvalue{}
		cl.Upvalues[i].Close()
		cl.Upvalues[i].SetValue(lv)
	}
	return cl
}

/* }}} */

/* toType {{{ */

func (ls *LState) ToBool(n int) bool {
	return ls.getV(n).asBool()
}

func (ls *LState) ToInt(n int) int {
	v := ls.getV(n)
	if v.isNumber() {
		return int(v.number())
	}
	if v.isString() {
		if num, err := parseNumber(v.str()); err == nil {
			return int(num)
		}
	}
	return 0
}

func (ls *LState) ToInt64(n int) int64 {
	v := ls.getV(n)
	if v.isNumber() {
		return int64(v.number())
	}
	if v.isString() {
		if num, err := parseNumber(v.str()); err == nil {
			return int64(num)
		}
	}
	return 0
}

func (ls *LState) ToNumber(n int) LNumber {
	return valAsNumber(ls.getV(n))
}

func (ls *LState) ToString(n int) string {
	return valAsString(ls.getV(n))
}

func (ls *LState) ToTable(n int) *LTable {
	v := ls.getV(n)
	if v.isTable() {
		return v.table()
	}
	return nil
}

func (ls *LState) ToFunction(n int) *LFunction {
	v := ls.getV(n)
	if v.isFunction() {
		return v.function()
	}
	return nil
}

func (ls *LState) ToUserData(n int) *LUserData {
	v := ls.getV(n)
	if v.isUserData() {
		return v.userData()
	}
	return nil
}

func (ls *LState) ToThread(n int) *LState {
	v := ls.getV(n)
	if v.isThread() {
		return v.thread()
	}
	return nil
}

/* }}} */

/* error & debug operations {{{ */

func (ls *LState) registryOverflow() {
	ls.RaiseError("registry overflow")
}

// This function is equivalent to luaL_error( http://www.lua.org/manual/5.1/manual.html#luaL_error ).
func (ls *LState) RaiseError(format string, args ...interface{}) {
	ls.raiseError(1, format, args...)
}

// This function is equivalent to lua_error( http://www.lua.org/manual/5.1/manual.html#lua_error ).
func (ls *LState) Error(lv LValue, level int) {
	if str, ok := lv.(LString); ok {
		ls.raiseError(level, string(str))
	} else {
		if ls.pcallDepth == 0 {
			ls.closeUpvalues(0)
		}
		ls.Push(lv)
		ls.Panic(ls)
	}
}

func (ls *LState) GetInfo(what string, dbg *Debug, fn LValue) (LValue, error) {
	frame := ls.debugFrame(dbg)
	if !strings.HasPrefix(what, ">") {
		if frame == nil || frame.Fn == nil {
			return LNil, newApiErrorS(ApiErrorRun, "can not get debug info(invalid debug frame)")
		}
		fn = frame.Fn
	} else {
		what = what[1:]
	}
	f, ok := fn.(*LFunction)
	if !ok {
		return LNil, newApiErrorS(ApiErrorRun, "can not get debug info(an object in not a function)")
	}

	retfn := false
	for _, c := range what {
		switch c {
		case 'f':
			retfn = true
		case 'S':
			if frame != nil && frame.Parent == nil {
				dbg.What = "main"
			} else if f.IsG {
				dbg.What = "G"
			} else if frame != nil && frame.TailCall > 0 {
				dbg.What = "tail"
			} else {
				dbg.What = "Lua"
			}
			if !f.IsG {
				dbg.Source = f.Proto.SourceName
				dbg.LineDefined = f.Proto.LineDefined
				dbg.LastLineDefined = f.Proto.LastLineDefined
			}
		case 'l':
			if !f.IsG && frame != nil && frame.Fn == f && frame.Pc > 0 && frame.Pc <= len(f.Proto.DbgSourcePositions) {
				dbg.CurrentLine = f.Proto.DbgSourcePositions[frame.Pc-1]
			} else {
				dbg.CurrentLine = -1
			}
		case 'u':
			dbg.NUpvalues = len(f.Upvalues)
		case 'n':
			if frame != nil {
				dbg.Name = ls.rawFrameFuncName(frame)
			}
		default:
			return LNil, newApiErrorS(ApiErrorRun, "invalid what: "+string(c))
		}
	}

	if retfn {
		return f, nil
	}
	return LNil, nil

}

func (ls *LState) GetStack(level int) (*Debug, bool) {
	frame := ls.currentFrame
	for ; level > 0 && frame != nil; frame = frame.Parent {
		level--
		if !frame.Fn.IsG {
			level -= frame.TailCall
		}
	}

	if level == 0 && frame != nil {
		return &Debug{frameIdx: frame.Idx, hasFrame: true}, true
	} else if level < 0 && ls.stack != nil && ls.stack.Sp() > 0 {
		f := ls.stack.At(0)
		return &Debug{frameIdx: f.Idx, hasFrame: true}, true
	}
	return &Debug{}, false
}

func (ls *LState) GetLocal(dbg *Debug, no int) (string, LValue) {
	frame := ls.debugFrame(dbg)
	if name := ls.findLocal(frame, no); len(name) > 0 {
		slotIdx := frame.LocalBase + no - 1
		if slotIdx < frame.LocalBase || slotIdx >= ls.reg.top {
			return name, LNil
		}
		return name, valToLValue(ls.reg.array[slotIdx])
	}
	return "", LNil
}

func (ls *LState) SetLocal(dbg *Debug, no int, lv LValue) string {
	frame := ls.debugFrame(dbg)
	if name := ls.findLocal(frame, no); len(name) > 0 {
		slotIdx := frame.LocalBase + no - 1
		if slotIdx < frame.LocalBase || slotIdx >= ls.reg.top {
			return ""
		}
		ls.reg.Set(slotIdx, lv)
		return name
	}
	return ""
}

func (ls *LState) GetUpvalue(fn *LFunction, no int) (string, LValue) {
	if fn.IsG {
		return "", LNil
	}

	no--
	if no >= 0 && no < len(fn.Upvalues) {
		return fn.Proto.DbgUpvalues[no], fn.Upvalues[no].Value()
	}
	return "", LNil
}

func (ls *LState) SetUpvalue(fn *LFunction, no int, lv LValue) string {
	if fn.IsG {
		return ""
	}

	no--
	if no >= 0 && no < len(fn.Upvalues) {
		fn.Upvalues[no].SetValue(lv)
		return fn.Proto.DbgUpvalues[no]
	}
	return ""
}

/* }}} */

/* env operations {{{ */

func (ls *LState) GetFEnv(obj LValue) LValue {
	switch lv := obj.(type) {
	case *LFunction:
		return lv.Env
	case *LUserData:
		return lv.Env
	case *LState:
		return lv.Env
	}
	return LNil
}

func (ls *LState) SetFEnv(obj LValue, env LValue) {
	tb, ok := env.(*LTable)
	if !ok {
		ls.RaiseError("cannot use %v as an environment", env.Type().String())
	}

	switch lv := obj.(type) {
	case *LFunction:
		lv.Env = tb
	case *LUserData:
		lv.Env = tb
	case *LState:
		lv.Env = tb
	}
	/* do nothing */
}

/* }}} */

/* table operations {{{ */

func (ls *LState) RawGet(tb *LTable, key LValue) LValue {
	return tb.RawGet(key)
}

func (ls *LState) RawGetInt(tb *LTable, key int) LValue {
	return tb.RawGetInt(key)
}

func (ls *LState) GetField(obj LValue, skey string) LValue {
	return ls.getFieldString(obj, skey)
}

func (ls *LState) GetTable(obj LValue, key LValue) LValue {
	return ls.getField(obj, key)
}

func (ls *LState) RawSet(tb *LTable, key LValue, value LValue) {
	kv := valFromLValue(key)
	if kv.isNil() {
		ls.RaiseError("table index is nil")
	} else if kv.isNumber() && math.IsNaN(float64(kv.number())) {
		ls.RaiseError("table index is NaN")
	}
	tb.rawSetV(kv, valFromLValue(value))
}

func (ls *LState) RawSetInt(tb *LTable, key int, value LValue) {
	tb.RawSetInt(key, value)
}

func (ls *LState) SetField(obj LValue, key string, value LValue) {
	ls.setFieldString(obj, key, value)
}

func (ls *LState) SetTable(obj LValue, key LValue, value LValue) {
	ls.setField(obj, key, value)
}

func (ls *LState) ForEach(tb *LTable, cb func(LValue, LValue)) {
	tb.ForEach(cb)
}

func (ls *LState) GetGlobal(name string) LValue {
	return valToLValue(ls.getFieldStringHashV(valTable(ls.G.Global), name, hashString(name)))
}

func (ls *LState) SetGlobal(name string, value LValue) {
	ls.setFieldStringHashV(valTable(ls.G.Global), name, hashString(name), valFromLValue(value))
}

func (ls *LState) Next(tb *LTable, key LValue) (LValue, LValue) {
	return tb.Next(key)
}

/* }}} */

/* unary operations {{{ */

func (ls *LState) ObjLen(v1 LValue) int {
	if v1.Type() == LTString {
		return len(string(v1.(LString)))
	}
	op := ls.metaOp1(v1, "__len")
	if op.Type() == LTFunction {
		ls.Push(op)
		ls.Push(v1)
		ls.Call(1, 1)
		ret := ls.reg.Pop()
		if ret.Type() == LTNumber {
			return int(ret.(LNumber))
		}
	} else if v1.Type() == LTTable {
		return v1.(*LTable).Len()
	}
	return 0
}

/* }}} */

/* binary operations {{{ */

func (ls *LState) Concat(values ...LValue) string {
	if len(values) == 0 {
		return ""
	}
	top := ls.reg.Top()
	for _, value := range values {
		ls.reg.PushV(valFromLValue(value))
	}
	ret := stringConcatV(ls, len(values), ls.reg.Top()-1)
	ls.reg.SetTop(top)
	return valAsString(ret)
}

func (ls *LState) LessThan(lhs, rhs LValue) bool {
	return lessThanV(ls, valFromLValue(lhs), valFromLValue(rhs))
}

func (ls *LState) Equal(lhs, rhs LValue) bool {
	return equalsV(ls, valFromLValue(lhs), valFromLValue(rhs), false)
}

func (ls *LState) RawEqual(lhs, rhs LValue) bool {
	return equalsV(ls, valFromLValue(lhs), valFromLValue(rhs), true)
}

/* }}} */

/* register operations {{{ */

func (ls *LState) Register(name string, fn LGFunction) {
	ls.SetGlobal(name, ls.NewFunction(fn))
}

/* }}} */

/* load and function call operations {{{ */

func (ls *LState) Load(reader io.Reader, name string) (*LFunction, error) {
	chunk, err := parse.Parse(reader, name)
	if err != nil {
		return nil, newApiErrorE(ApiErrorSyntax, err)
	}
	proto, err := Compile(chunk, name)
	if err != nil {
		return nil, newApiErrorE(ApiErrorSyntax, err)
	}
	if p := ls.G.shapePool; p != nil {
		p.seedProtoShapes(proto)
	}
	return newLFunctionL(proto, ls.currentEnv(), 0), nil
}

func (ls *LState) Call(nargs, nret int) {
	ls.callR(nargs, nret, -1)
}

func (ls *LState) PCall(nargs, nret int, errfunc *LFunction) (err error) {
	err = nil
	sp := ls.stack.Sp()
	base := ls.reg.Top() - nargs - 1
	oldpanic := ls.Panic
	oldHasErrorFunc := ls.hasErrorFunc
	ls.Panic = panicWithoutTraceback
	ls.pcallDepth++
	if errfunc != nil {
		ls.hasErrorFunc = true
	}
	defer func() {
		ls.Panic = oldpanic
		ls.hasErrorFunc = oldHasErrorFunc
		rcv := recover()
		if rcv != nil {
			if _, ok := rcv.(*ApiError); !ok {
				err = newApiErrorS(ApiErrorPanic, fmt.Sprint(rcv))
				if ls.Options.IncludeGoStackTrace {
					buf := make([]byte, 4096)
					runtime.Stack(buf, false)
					err.(*ApiError).StackTrace = strings.Trim(string(buf), "\000") + "\n" + ls.stackTrace(0)
				}
			} else {
				err = rcv.(*ApiError)
			}
			if errfunc != nil {
				func() {
					ls.Panic = panicWithoutTraceback
					defer func() {
						ls.Panic = oldpanic
						if rcv2 := recover(); rcv2 != nil {
							if _, ok := rcv2.(*ApiError); !ok {
								err = newApiErrorS(ApiErrorPanic, fmt.Sprint(rcv2))
								if ls.Options.IncludeGoStackTrace {
									buf := make([]byte, 4096)
									runtime.Stack(buf, false)
									err.(*ApiError).StackTrace = strings.Trim(string(buf), "\000") + ls.stackTrace(0)
								}
							} else {
								err = rcv2.(*ApiError)
								err.(*ApiError).StackTrace = ls.stackTrace(0)
							}
						}
					}()
					ls.Push(errfunc)
					ls.Push(err.(*ApiError).Object)
					ls.Call(1, 1)
					err = newApiError(ApiErrorError, ls.Get(-1))
				}()
			} else if len(err.(*ApiError).StackTrace) == 0 {
				err.(*ApiError).StackTrace = ls.stackTrace(0)
			}
			ls.closeUpvalues(base)
			ls.stack.SetSp(sp)
			ls.currentFrame = ls.stack.Last()
			ls.reg.SetTop(base)
		}
		ls.pcallDepth--
		ls.stack.SetSp(sp)
		ls.currentFrame = ls.stack.Last()
	}()

	ls.Call(nargs, nret)

	return
}

func (ls *LState) protectedRegistryOverflow() error {
	ae := newApiErrorS(ApiErrorRun, "registry overflow")
	ae.StackTrace = ls.stackTrace(0)
	return ae
}

func (ls *LState) GPCall(fn LGFunction, data LValue) error {
	if need := ls.reg.top + 2; need > cap(ls.reg.array) && need > ls.reg.maxSize {
		return ls.protectedRegistryOverflow()
	}
	ls.Push(newLFunctionG(fn, ls.currentEnv(), 0))
	ls.Push(data)
	return ls.PCall(1, MultRet, nil)
}

func (ls *LState) CallByParam(cp P, args ...LValue) error {
	if cp.Protect {
		if need := ls.reg.top + 1 + len(args); need > cap(ls.reg.array) && need > ls.reg.maxSize {
			return ls.protectedRegistryOverflow()
		}
	}
	ls.Push(cp.Fn)
	for _, arg := range args {
		ls.Push(arg)
	}

	if cp.Protect {
		return ls.PCall(len(args), cp.NRet, cp.Handler)
	}
	ls.Call(len(args), cp.NRet)
	return nil
}

/* }}} */

/* metatable operations {{{ */

func (ls *LState) GetMetatable(obj LValue) LValue {
	return ls.metatable(obj, false)
}

func (ls *LState) SetMetatable(obj LValue, mt LValue) {
	switch t := mt.(type) {
	case *LNilType:
	case *LTable:
		if t == nil {
			mt = LNil
		}
	default:
		ls.RaiseError("metatable must be a table or nil, but got %v", mt.Type().String())
	}

	switch v := obj.(type) {
	case *LTable:
		v.Metatable = mt
	case *LUserData:
		v.Metatable = mt
	default:
		ls.G.setBuiltinMt(obj.Type(), mt)
	}
}

/* }}} */

/* coroutine operations {{{ */

func (ls *LState) isNormalThread(th *LState) bool {
	if th == ls.G.MainThread && ls.G.CurrentThread != th {
		return true
	}
	for p := ls.Parent; p != nil; p = p.Parent {
		if p == th {
			return true
		}
	}
	if cur := ls.G.CurrentThread; cur != nil && cur != ls {
		for p := cur.Parent; p != nil; p = p.Parent {
			if p == th {
				return true
			}
		}
	}
	return false
}

func (ls *LState) Status(th *LState) string {
	status := "suspended"
	if th == nil || th.Dead || th.IsClosed() {
		status = "dead"
	} else if ls.G.CurrentThread == th {
		status = "running"
	} else if ls.isNormalThread(th) {
		status = "normal"
	}
	return status
}

func (ls *LState) Resume(th *LState, fn *LFunction, args ...LValue) (st ResumeState, err error, ret []LValue) {
	if th == nil {
		return ResumeError, newApiErrorS(ApiErrorRun, "can not resume a nil thread"), nil
	}
	if ls.IsClosed() || (ls.G != nil && ls.G.MainThread != nil && ls.G.MainThread.IsClosed()) {
		return ResumeError, newApiErrorS(ApiErrorRun, "can not resume from a closed state"), nil
	}
	if ls.G == nil || th.G == nil || th.G != ls.G {
		return ResumeError, newApiErrorS(ApiErrorRun, "can not resume a thread from a different state"), nil
	}
	if ls.G.CurrentThread == th || ls == th {
		return ResumeError, newApiErrorS(ApiErrorRun, "can not resume a running thread"), nil
	}
	if th.Dead || th.IsClosed() {
		return ResumeError, newApiErrorS(ApiErrorRun, "can not resume a dead thread"), nil
	}
	if ls.isNormalThread(th) {
		return ResumeError, newApiErrorS(ApiErrorRun, "can not resume a normal thread"), nil
	}
	isstarted := th.isStarted()
	if !isstarted && th.stack.IsEmpty() {
		if fn == nil {
			return ResumeError, newApiErrorS(ApiErrorRun, "cannot resume a thread without a function"), nil
		}
		base := 0
		th.stack.Push(callFrame{
			Fn:         fn,
			Pc:         0,
			Base:       base,
			LocalBase:  base + 1,
			ReturnBase: base,
			NArgs:      0,
			NRet:       MultRet,
			Parent:     nil,
			TailCall:   0,
		})
	}

	th.Parent = ls
	ls.G.CurrentThread = th
	oldWrapped := th.wrapped
	th.wrapped = false
	top := ls.GetTop()
	oldPanic := ls.Panic
	ls.Panic = panicWithoutTraceback
	ls.pcallDepth++
	defer func() {
		th.wrapped = oldWrapped
		ls.pcallDepth--
		ls.Panic = oldPanic
		if rcv := recover(); rcv != nil {
			ls.G.CurrentThread = ls
			th.Parent = nil
			ls.SetTop(top)
			if ae, ok := rcv.(*ApiError); ok {
				err = ae
			} else {
				err = newApiErrorS(ApiErrorPanic, fmt.Sprint(rcv))
			}
			st = ResumeError
			ret = nil
		}
	}()
	threadRunWithSetup(th, func() {
		if !isstarted {
			cf := th.stack.Last()
			th.currentFrame = cf
			th.Panic = panicWithoutTraceback
			th.SetTop(0)
			if n := len(args); n > 0 {
				req := th.reg.top + n
				if !cf.Fn.IsG && cf.Fn.Proto != nil {
					if frameReq := cf.LocalBase + int(cf.Fn.Proto.NumUsedRegisters); frameReq > req {
						req = frameReq
					}
				}
				th.reg.checkSize(req)
				arr := th.reg.array
				top := th.reg.top
				for i, arg := range args {
					arr[top+i] = valFromLValue(arg)
				}
				th.reg.top = top + n
			}
			cf.NArgs = len(args)
			th.initCallFrame(cf)
		} else {
			if n := len(args); n > 0 {
				th.reg.checkSize(th.reg.top + n)
				arr := th.reg.array
				top := th.reg.top
				for i, arg := range args {
					arr[top+i] = valFromLValue(arg)
				}
				th.reg.top = top + n
			}
			th.adjustResumeTop()
		}
	})
	haserror := LVIsFalse(ls.Get(top + 1))
	nret := ls.GetTop() - top - 1
	if nret < 1 {
		nret = 1
	}
	ret = make([]LValue, 0, nret)
	for idx := top + 2; idx <= ls.GetTop(); idx++ {
		ret = append(ret, ls.Get(idx))
	}
	if len(ret) == 0 {
		ret = append(ret, LNil)
	}
	ls.SetTop(top)

	if haserror {
		return ResumeError, newApiError(ApiErrorRun, ret[0]), nil
	} else if th.stack.IsEmpty() {
		return ResumeOK, nil, ret
	}
	return ResumeYield, nil, ret
}

func (ls *LState) Yield(values ...LValue) int {
	ls.SetTop(0)
	for _, lv := range values {
		ls.Push(lv)
	}
	return -1
}

func (ls *LState) XMoveTo(other *LState, n int) {
	if ls == other || n <= 0 {
		return
	}
	top := ls.GetTop()
	n = intMin(n, top)
	if n <= 0 {
		return
	}
	dstReg := other.reg
	dstTop := dstReg.top
	dstReg.checkSize(dstTop + n)
	srcReg := ls.reg
	srcStart := ls.currentLocalBase() + top - n
	srcEnd := srcStart + n
	srcArr := srcReg.array
	dstArr := dstReg.array
	if n == 1 {
		dstArr[dstTop] = srcArr[srcStart]
		setSlotNil(&srcArr[srcStart])
	} else {
		copy(dstArr[dstTop:dstTop+n], srcArr[srcStart:srcEnd])
		for i := srcStart; i < srcEnd; i++ {
			setSlotNil(&srcArr[i])
		}
	}
	dstReg.top = dstTop + n
	srcReg.top = srcStart
}

/* }}} */

/* GopherLua original APIs {{{ */

// Set maximum memory size. This function can only be called from the main thread.
func (ls *LState) SetMx(mx int) {
	if ls.Parent != nil {
		ls.RaiseError("sub threads are not allowed to set a memory limit")
	}
	go func() {
		limit := uint64(mx * 1024 * 1024) //MB
		var s runtime.MemStats
		for atomic.LoadInt32(&ls.stop) == 0 {
			runtime.ReadMemStats(&s)
			if s.Alloc >= limit {
				fmt.Println("out of memory")
				os.Exit(3)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
}

// SetContext set a context ctx to this LState. The provided ctx must be non-nil.
func (ls *LState) SetContext(ctx context.Context) {
	ls.ctx = ctx
}

// Context returns the LState's context. To change the context, use WithContext.
func (ls *LState) Context() context.Context {
	return ls.ctx
}

// RemoveContext removes the context associated with this LState and returns this context.
func (ls *LState) RemoveContext() context.Context {
	oldctx := ls.ctx
	ls.ctx = nil
	return oldctx
}

// Converts the Lua value at the given acceptable index to the chan LValue.
func (ls *LState) ToChannel(n int) chan LValue {
	v := ls.getV(n)
	if v.isChannel() {
		return (chan LValue)(v.channel())
	}
	return nil
}

// RemoveCallerFrame removes the stack frame above the current stack frame. This is useful in tail calls. It returns
// the new current frame.
func (ls *LState) RemoveCallerFrame() *callFrame {
	cs := ls.stack
	sp := cs.Sp()
	parentFrame := cs.At(sp - 2)
	currentFrame := cs.At(sp - 1)
	parentsParentFrame := parentFrame.Parent
	*parentFrame = *currentFrame
	parentFrame.Parent = parentsParentFrame
	parentFrame.Idx = sp - 2
	popped := cs.Pop()
	popped.Fn = nil
	popped.Parent = nil
	return parentFrame
}

/* }}} */

/* }}} */

//
