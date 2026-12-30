package lua

import (
	"fmt"
	"math"
	"reflect"
	"sync/atomic"

	"github.com/slatebit/gluavm/ast"
)

var globalProtoICID uint64

/* internal constants & structs  {{{ */

const maxRegisters = 200

type expContextType int

const (
	ecGlobal expContextType = iota
	ecUpvalue
	ecLocal
	ecTable
	ecVararg
	ecMethod
	ecNone
)

const regNotDefined = opMaxArgsA + 1
const labelNoJump = 0

type expcontext struct {
	ctype expContextType
	reg   int
	// varargopt >= 0: wants varargopt+1 results, i.e  a = func()
	// varargopt = -1: ignore results             i.e  func()
	// varargopt = -2: receive all results        i.e  a = {func()}
	varargopt int
}

type assigncontext struct {
	ec       *expcontext
	keyrk    int
	valuerk  int
	keyks    bool
	needmove bool
}

type lblabels struct {
	t int
	f int
	e int
	b bool
}

type constLValueExpr struct {
	ast.ExprBase

	Value LValue
}

// }}}

/* utilities {{{ */
var _ecnone0 = &expcontext{ecNone, regNotDefined, 0}
var _ecnonem1 = &expcontext{ecNone, regNotDefined, -1}
var _ecnonem2 = &expcontext{ecNone, regNotDefined, -2}
var ecfuncdef = &expcontext{ecMethod, regNotDefined, 0}

func ecupdate(ec *expcontext, ctype expContextType, reg, varargopt int) {
	if ec == _ecnone0 || ec == _ecnonem1 || ec == _ecnonem2 {
		panic("can not update ec cache")
	}
	ec.ctype = ctype
	ec.reg = reg
	ec.varargopt = varargopt
}

func ecnone(varargopt int) *expcontext {
	switch varargopt {
	case 0:
		return _ecnone0
	case -1:
		return _ecnonem1
	case -2:
		return _ecnonem2
	}
	return &expcontext{ecNone, regNotDefined, varargopt}
}

func shouldmove(ec *expcontext, reg int) bool {
	return ec.ctype == ecLocal && ec.reg != regNotDefined && ec.reg != reg
}

func sline(pos ast.PositionHolder) int {
	return pos.Line()
}

func eline(pos ast.PositionHolder) int {
	line := pos.LastLine()
	if line == 0 {
		return pos.Line()
	}
	return line
}

func savereg(ec *expcontext, reg int) int {
	if ec.ctype != ecLocal || ec.reg == regNotDefined {
		return reg
	}
	return ec.reg
}

func raiseCompileError(context *funcContext, line int, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	panic(&CompileError{context: context, Line: line, Message: msg})
}

func isVarArgReturnExpr(expr ast.Expr) bool {
	switch ex := expr.(type) {
	case *ast.FuncCallExpr:
		return !ex.AdjustRet
	case *ast.Comma3Expr:
		return !ex.AdjustRet
	}
	return false
}

func lnumberValue(expr ast.Expr) (LNumber, bool) {
	if ex, ok := expr.(*ast.NumberExpr); ok {
		lv, err := parseNumber(ex.Value)
		if err != nil {
			lv = LNumber(math.NaN())
		}
		return lv, true
	} else if ex, ok := expr.(*constLValueExpr); ok {
		return ex.Value.(LNumber), true
	}
	return 0, false
}

/* utilities }}} */

type gotoLabelDesc struct { // {{{
	Id                 int
	Name               string
	Pc                 int
	Line               int
	NumActiveLocalVars int
}

func newLabelDesc(id int, name string, pc, line, n int) *gotoLabelDesc {
	return &gotoLabelDesc{
		Id:                 id,
		Name:               name,
		Pc:                 pc,
		Line:               line,
		NumActiveLocalVars: n,
	}
}

func (l *gotoLabelDesc) SetNumActiveLocalVars(n int) {
	l.NumActiveLocalVars = n
} // }}}

type CompileError struct { // {{{
	context *funcContext
	Line    int
	Message string
}

func (e *CompileError) Error() string {
	return fmt.Sprintf("compile error near line(%v) %v: %v", e.Line, e.context.Proto.SourceName, e.Message)
} // }}}

type codeStore struct { // {{{
	codes    []uint32
	lines    []int
	pc       int
	overflow bool
}

func (cd *codeStore) Add(inst uint32, line int) {
	if l := len(cd.codes); l <= 0 || cd.pc == l {
		cd.codes = append(cd.codes, inst)
		cd.lines = append(cd.lines, line)
	} else {
		cd.codes[cd.pc] = inst
		cd.lines[cd.pc] = line
	}
	cd.pc++
}

func (cd *codeStore) AddABC(op int, a int, b int, c int, line int) {
	if a > opMaxArgsA || b > opMaxArgsB || c > opMaxArgsC {
		cd.overflow = true
	} else {
		switch op {
		case OP_MOVE, OP_LOADNIL, OP_GETTABLE, OP_GETTABLEKS, OP_SELF, OP_UNM, OP_NOT, OP_LEN, OP_TESTSET:
			if b > opMaxArgsA {
				cd.overflow = true
			}
		case OP_CONCAT:
			if b > opMaxArgsA || c > opMaxArgsA {
				cd.overflow = true
			}
		}
	}
	cd.Add(opCreateABC(op, a, b, c), line)
}

func (cd *codeStore) AddABx(op int, a int, bx int, line int) {
	if a > opMaxArgsA {
		cd.overflow = true
	}
	cd.Add(opCreateABx(op, a, bx), line)
}

func (cd *codeStore) AddASbx(op int, a int, sbx int, line int) {
	if a > opMaxArgsA {
		cd.overflow = true
	}
	cd.Add(opCreateASbx(op, a, sbx), line)
}

func (cd *codeStore) PropagateKMV(top int, save *int, reg *int, inc int) {
	lastinst := cd.Last()
	if opGetArgA(lastinst) >= top {
		switch opGetOpCode(lastinst) {
		case OP_LOADK:
			cindex := opGetArgBx(lastinst)
			if cindex <= opMaxIndexRk {
				cd.Pop()
				*save = opRkAsk(cindex)
				return
			}
		case OP_MOVE:
			cd.Pop()
			*save = opGetArgB(lastinst)
			return
		}
	}
	*save = *reg
	*reg = *reg + inc
}

func (cd *codeStore) PropagateMV(top int, save *int, reg *int, inc int) {
	lastinst := cd.Last()
	if opGetArgA(lastinst) >= top {
		switch opGetOpCode(lastinst) {
		case OP_MOVE:
			cd.Pop()
			*save = opGetArgB(lastinst)
			return
		}
	}
	*save = *reg
	*reg = *reg + inc
}

func (cd *codeStore) AddLoadNil(a, b, line int) {
	// this method used to merge multiple consecutive LOADNIL instructions
	// of consecutive registers into a single LOADNIL instruction, but it
	// caused issues when the merged instructions were JMP targets, and so
	// generated invalid code; so the merging functionality has been removed.
	// It is safe to merge the LOADNIL instructions under certain conditions,
	// but additional logic / complexity would be needed here.
	cd.AddABC(OP_LOADNIL, a, b, 0, line)
}

func (cd *codeStore) SetOpCode(pc int, v int) {
	opSetOpCode(&cd.codes[pc], v)
}

func (cd *codeStore) SetA(pc int, v int) {
	opSetArgA(&cd.codes[pc], v)
}

func (cd *codeStore) SetB(pc int, v int) {
	opSetArgB(&cd.codes[pc], v)
}

func (cd *codeStore) SetC(pc int, v int) {
	opSetArgC(&cd.codes[pc], v)
}

func (cd *codeStore) SetBx(pc int, v int) {
	opSetArgBx(&cd.codes[pc], v)
}

func (cd *codeStore) SetSbx(pc int, v int) {
	opSetArgSbx(&cd.codes[pc], v)
}

func (cd *codeStore) At(pc int) uint32 {
	return cd.codes[pc]
}

func (cd *codeStore) List() []uint32 {
	return cd.codes[:cd.pc]
}

func (cd *codeStore) PosList() []int {
	return cd.lines[:cd.pc]
}

func (cd *codeStore) LastPC() int {
	return cd.pc - 1
}

func (cd *codeStore) Last() uint32 {
	if cd.pc == 0 {
		return opInvalidInstruction
	}
	return cd.codes[cd.pc-1]
}

func (cd *codeStore) Pop() {
	cd.pc--
} /* }}} Code */

/* {{{ VarNamePool */

type varNamePoolValue struct {
	Index  int
	DbgIdx int
	Name   string
}

type varNamePool struct {
	names   []string
	dbgIdxs []int
	offset  int
}

func newVarNamePool(offset int) *varNamePool {
	return &varNamePool{make([]string, 0, 16), make([]int, 0, 16), offset}
}

func (vp *varNamePool) Names() []string {
	return vp.names
}

func (vp *varNamePool) List() []varNamePoolValue {
	result := make([]varNamePoolValue, len(vp.names), len(vp.names))
	for i, name := range vp.names {
		result[i].Index = i + vp.offset
		result[i].DbgIdx = vp.dbgIdxs[i]
		result[i].Name = name
	}
	return result
}

func (vp *varNamePool) LastIndex() int {
	return vp.offset + len(vp.names)
}

func (vp *varNamePool) Find(name string) int {
	for i := len(vp.names) - 1; i >= 0; i-- {
		if vp.names[i] == name {
			return i + vp.offset
		}
	}
	return -1
}

func (vp *varNamePool) RegisterUnique(name string) int {
	index := vp.Find(name)
	if index < 0 {
		return vp.Register(name)
	}
	return index
}

func (vp *varNamePool) Register(name string) int {
	return vp.RegisterLocal(name, -1)
}

func (vp *varNamePool) RegisterLocal(name string, dbgIdx int) int {
	vp.names = append(vp.names, name)
	vp.dbgIdxs = append(vp.dbgIdxs, dbgIdx)
	return len(vp.names) - 1 + vp.offset
}

/* }}} VarNamePool */

/* FuncContext {{{ */

type codeBlock struct {
	LocalVars      *varNamePool
	BreakLabel     int
	Parent         *codeBlock
	RefUpvalue     bool
	LineStart      int
	LastLine       int
	labels         map[string]*gotoLabelDesc
	firstGotoIndex int
}

func newCodeBlock(localvars *varNamePool, blabel int, parent *codeBlock, pos ast.PositionHolder, firstGotoIndex int) *codeBlock {
	bl := &codeBlock{localvars, blabel, parent, false, 0, 0, map[string]*gotoLabelDesc{}, firstGotoIndex}
	if pos != nil {
		bl.LineStart = pos.Line()
		bl.LastLine = pos.LastLine()
	}
	return bl
}

func (b *codeBlock) AddLabel(label *gotoLabelDesc) *gotoLabelDesc {
	if old, ok := b.labels[label.Name]; ok {
		return old
	}
	b.labels[label.Name] = label
	return nil
}

func (b *codeBlock) GetLabel(label string) *gotoLabelDesc {
	if v, ok := b.labels[label]; ok {
		return v
	}
	return nil
}

func (b *codeBlock) LocalVarsCount() int {
	count := 0
	for block := b; block != nil; block = block.Parent {
		count += len(block.LocalVars.Names())
	}
	return count
}

type funcContext struct {
	Proto           *FunctionProto
	Code            *codeStore
	Parent          *funcContext
	Upvalues        *varNamePool
	Block           *codeBlock
	Blocks          []*codeBlock
	regTop          int
	labelId         int
	labelPc         map[int]int
	gotosCount      int
	unresolvedGotos map[int]*gotoLabelDesc
	shapeIntern     *shapeInterner
	rootIntern      shapeInterner
	recordLayoutMap map[string]int
	recordInitMap   map[string]int
	reservedLayouts int
}

func newFuncContext(sourcename string, parent *funcContext) *funcContext {
	fc := &funcContext{
		Proto:           newFunctionProto(sourcename),
		Code:            &codeStore{codes: make([]uint32, 0, 1024), lines: make([]int, 0, 1024)},
		Parent:          parent,
		Upvalues:        newVarNamePool(0),
		Block:           newCodeBlock(newVarNamePool(0), labelNoJump, nil, nil, 0),
		regTop:          0,
		labelId:         1,
		labelPc:         map[int]int{},
		gotosCount:      0,
		unresolvedGotos: map[int]*gotoLabelDesc{},
	}
	if parent != nil {
		fc.shapeIntern = parent.shapeIntern
	} else {
		fc.shapeIntern = &fc.rootIntern
	}
	fc.Blocks = []*codeBlock{fc.Block}
	return fc
}

func (fc *funcContext) CheckUnresolvedGoto() {
	for i := fc.Block.firstGotoIndex; i < fc.gotosCount; i++ {
		gotoLabel, ok := fc.unresolvedGotos[i]
		if !ok {
			continue
		}
		raiseCompileError(fc, fc.Proto.LastLineDefined, "no visible label '%s' for <goto> at line %d", gotoLabel.Name, gotoLabel.Line)
	}
}

func (fc *funcContext) AddUnresolvedGoto(label *gotoLabelDesc) {
	fc.unresolvedGotos[fc.gotosCount] = label
	fc.gotosCount++
}

func (fc *funcContext) AddNamedLabel(label *gotoLabelDesc) {
	if old := fc.Block.AddLabel(label); old != nil {
		raiseCompileError(fc, label.Line+1, "label '%s' already defined on line %d", label.Name, old.Line)
	}
	fc.SetLabelPc(label.Id, label.Pc)
}

func (fc *funcContext) GetNamedLabel(name string) *gotoLabelDesc {
	return fc.Block.GetLabel(name)
}

func (fc *funcContext) ResolveGoto(from, to *gotoLabelDesc, index int) {
	if from.NumActiveLocalVars < to.NumActiveLocalVars {
		varName := fc.Block.LocalVars.Names()[len(fc.Block.LocalVars.Names())-1]
		raiseCompileError(fc, to.Line+1, "<goto %s> at line %d jumps into the scope of local '%s'", to.Name, from.Line, varName)
	}
	fc.Code.SetSbx(from.Pc, to.Id)
	delete(fc.unresolvedGotos, index)
}

func (fc *funcContext) FindLabel(block *codeBlock, gotoLabel *gotoLabelDesc, i int) bool {
	target := block.GetLabel(gotoLabel.Name)
	if target != nil {
		if gotoLabel.NumActiveLocalVars > target.NumActiveLocalVars && block.RefUpvalue {
			fc.Code.SetA(gotoLabel.Pc-1, target.NumActiveLocalVars)
		}
		fc.ResolveGoto(gotoLabel, target, i)
		return true
	}
	return false
}

func (fc *funcContext) ResolveCurrentBlockGotosWithParentBlock() {
	blockActiveLocalVars := fc.Block.Parent.LocalVarsCount()
	for i := fc.Block.firstGotoIndex; i < fc.gotosCount; i++ {
		gotoLabel, ok := fc.unresolvedGotos[i]
		if !ok {
			continue
		}
		if gotoLabel.NumActiveLocalVars > blockActiveLocalVars {
			if fc.Block.RefUpvalue {
				fc.Code.SetA(gotoLabel.Pc-1, blockActiveLocalVars)
			}
			gotoLabel.SetNumActiveLocalVars(blockActiveLocalVars)
		}
		fc.FindLabel(fc.Block.Parent, gotoLabel, i)
	}
}

func (fc *funcContext) ResolveForwardGoto(target *gotoLabelDesc) {
	for i := fc.Block.firstGotoIndex; i <= fc.gotosCount; i++ {
		gotoLabel, ok := fc.unresolvedGotos[i]
		if !ok {
			continue
		}
		if gotoLabel.Name == target.Name {
			fc.ResolveGoto(gotoLabel, target, i)
		}
	}
}

func (fc *funcContext) NewLabel() int {
	ret := fc.labelId
	if ret > opMaxArgSbx {
		raiseCompileError(fc, fc.Proto.LineDefined, "control structure too long")
	}
	fc.labelId++
	return ret
}

func (fc *funcContext) SetLabelPc(label int, pc int) {
	fc.labelPc[label] = pc
}

func (fc *funcContext) GetLabelPc(label int) int {
	return fc.labelPc[label]
}

func (fc *funcContext) ConstIndex(value LValue) int {
	ctype := value.Type()
	if ctype == LTNumber {
		vbits := math.Float64bits(float64(value.(LNumber)))
		for i, lv := range fc.Proto.Constants {
			if lv.Type() == LTNumber && math.Float64bits(float64(lv.(LNumber))) == vbits {
				return i
			}
		}
	} else {
		for i, lv := range fc.Proto.Constants {
			if lv.Type() == ctype && lv == value {
				return i
			}
		}
	}
	fc.Proto.Constants = append(fc.Proto.Constants, value)
	v := len(fc.Proto.Constants) - 1
	if v > opMaxArgBx {
		raiseCompileError(fc, fc.Proto.LineDefined, "too many constants")
	}
	return v
}
func (fc *funcContext) BlockLocalVarsCount() int {
	count := 0
	for block := fc.Block; block != nil; block = block.Parent {
		count += len(block.LocalVars.Names())
	}
	return count
}

func (fc *funcContext) RegisterLocalVar(name string) int {
	dbgIdx := len(fc.Proto.DbgLocals)
	ret := fc.Block.LocalVars.RegisterLocal(name, dbgIdx)
	fc.Proto.DbgLocals = append(fc.Proto.DbgLocals, &DbgLocalInfo{Name: name, StartPc: fc.Code.LastPC() + 1})
	fc.SetRegTop(fc.RegTop() + 1)
	return ret
}

func (fc *funcContext) FindLocalVarAndBlock(name string) (int, *codeBlock) {
	for block := fc.Block; block != nil; block = block.Parent {
		if index := block.LocalVars.Find(name); index > -1 {
			return index, block
		}
	}
	return -1, nil
}

func (fc *funcContext) FindLocalVar(name string) int {
	idx, _ := fc.FindLocalVarAndBlock(name)
	return idx
}

func (fc *funcContext) LocalVars() []varNamePoolValue {
	result := make([]varNamePoolValue, 0, 32)
	for _, block := range fc.Blocks {
		result = append(result, block.LocalVars.List()...)
	}
	return result
}

func (fc *funcContext) EnterBlock(blabel int, pos ast.PositionHolder) {
	fc.Block = newCodeBlock(newVarNamePool(fc.RegTop()), blabel, fc.Block, pos, fc.gotosCount)
	fc.Blocks = append(fc.Blocks, fc.Block)
}

func (fc *funcContext) CloseUpvalues() int {
	n := -1
	if fc.Block.RefUpvalue {
		n = fc.Block.Parent.LocalVars.LastIndex()
		fc.Code.AddABC(OP_CLOSE, n, 0, 0, fc.Block.LastLine)
	}
	return n
}

func (fc *funcContext) LeaveBlock() int {
	closed := fc.CloseUpvalues()
	fc.EndScope()

	if fc.Block.Parent != nil {
		fc.ResolveCurrentBlockGotosWithParentBlock()
	}
	fc.Block = fc.Block.Parent
	fc.SetRegTop(fc.Block.LocalVars.LastIndex())
	return closed
}

func (fc *funcContext) EndScope() {
	for _, vr := range fc.Block.LocalVars.List() {
		if vr.DbgIdx >= 0 && vr.DbgIdx < len(fc.Proto.DbgLocals) {
			fc.Proto.DbgLocals[vr.DbgIdx].EndPc = fc.Code.LastPC()
		}
	}
}

func (fc *funcContext) SetRegTop(top int) {
	if top > maxRegisters {
		raiseCompileError(fc, fc.Proto.LineDefined, "too many local variables")
	}
	fc.regTop = top
}

func (fc *funcContext) RegTop() int {
	return fc.regTop
}

/* FuncContext }}} */

func compileChunk(context *funcContext, chunk []ast.Stmt, untilFollows bool) { // {{{
	for i, stmt := range chunk {
		lastStmt := true
		for j := i + 1; j < len(chunk); j++ {
			_, ok := chunk[j].(*ast.LabelStmt)
			if !ok {
				lastStmt = false
				break
			}
		}
		compileStmt(context, stmt, lastStmt && !untilFollows)
	}
} // }}}

func compileBlock(context *funcContext, chunk []ast.Stmt) { // {{{
	if len(chunk) == 0 {
		return
	}
	ph := &ast.Node{}
	ph.SetLine(sline(chunk[0]))
	ph.SetLastLine(eline(chunk[len(chunk)-1]))
	context.EnterBlock(labelNoJump, ph)
	for i, stmt := range chunk {
		lastStmt := true
		for j := i + 1; j < len(chunk); j++ {
			_, ok := chunk[j].(*ast.LabelStmt)
			if !ok {
				lastStmt = false
				break
			}
		}
		compileStmt(context, stmt, lastStmt)
	}
	context.LeaveBlock()
} // }}}

func compileStmt(context *funcContext, stmt ast.Stmt, isLastStmt bool) { // {{{
	switch st := stmt.(type) {
	case *ast.AssignStmt:
		compileAssignStmt(context, st)
	case *ast.LocalAssignStmt:
		compileLocalAssignStmt(context, st)
	case *ast.FuncCallStmt:
		compileFuncCallExpr(context, context.RegTop(), st.Expr.(*ast.FuncCallExpr), ecnone(-1))
	case *ast.DoBlockStmt:
		context.EnterBlock(labelNoJump, st)
		compileChunk(context, st.Stmts, false)
		context.LeaveBlock()
	case *ast.WhileStmt:
		compileWhileStmt(context, st)
	case *ast.RepeatStmt:
		compileRepeatStmt(context, st)
	case *ast.FuncDefStmt:
		compileFuncDefStmt(context, st)
	case *ast.ReturnStmt:
		compileReturnStmt(context, st)
	case *ast.IfStmt:
		compileIfStmt(context, st)
	case *ast.BreakStmt:
		compileBreakStmt(context, st)
	case *ast.NumberForStmt:
		compileNumberForStmt(context, st)
	case *ast.GenericForStmt:
		compileGenericForStmt(context, st)
	case *ast.LabelStmt:
		compileLabelStmt(context, st, isLastStmt)
	case *ast.GotoStmt:
		compileGotoStmt(context, st)
	}
} // }}}

func lhsAssignsLocal(context *funcContext, lhs []ast.Expr, localReg int) bool {
	for _, ex := range lhs {
		if id, ok := ex.(*ast.IdentExpr); ok {
			if getIdentRefType(context, context, id) == ecLocal && context.FindLocalVar(id.Value) == localReg {
				return true
			}
		}
	}
	return false
}

func isConstNumExpr(expr ast.Expr) bool {
	switch ex := expr.(type) {
	case *ast.NumberExpr:
		_, err := parseNumber(ex.Value)
		return err == nil
	case *constLValueExpr:
		_, ok := ex.Value.(LNumber)
		return ok
	case *ast.UnaryMinusOpExpr:
		return isConstNumExpr(ex.Expr)
	case *ast.ArithmeticOpExpr:
		return isConstNumExpr(ex.Lhs) && isConstNumExpr(ex.Rhs)
	default:
		return false
	}
}

func isConstConcatExpr(expr ast.Expr) bool {
	switch ex := expr.(type) {
	case *ast.StringExpr:
		return true
	case *ast.NumberExpr, *ast.UnaryMinusOpExpr, *ast.ArithmeticOpExpr:
		return isConstNumExpr(ex)
	case *constLValueExpr:
		switch ex.Value.(type) {
		case LString, LNumber:
			return true
		}
		return false
	case *ast.StringConcatOpExpr:
		return isConstConcatExpr(ex.Lhs) && isConstConcatExpr(ex.Rhs)
	default:
		return false
	}
}

func isConstStringExpr(expr ast.Expr) bool {
	switch ex := expr.(type) {
	case *ast.StringExpr:
		return true
	case *constLValueExpr:
		_, ok := ex.Value.(LString)
		return ok
	case *ast.StringConcatOpExpr:
		return isConstConcatExpr(ex)
	default:
		return false
	}
}

func isPureConstScalarExpr(expr ast.Expr) bool {
	switch ex := expr.(type) {
	case *ast.NilExpr, *ast.FalseExpr, *ast.TrueExpr, *ast.StringExpr:
		return true
	case *ast.NumberExpr, *ast.UnaryMinusOpExpr, *ast.ArithmeticOpExpr:
		return isConstNumExpr(ex)
	case *constLValueExpr:
		switch ex.Value.(type) {
		case *LNilType, LBool, LNumber, LString:
			return true
		}
		return false
	case *ast.StringConcatOpExpr:
		return isConstConcatExpr(ex)
	case *ast.UnaryNotOpExpr:
		return isPureConstScalarExpr(ex.Expr)
	case *ast.UnaryLenOpExpr:
		return isConstStringExpr(ex.Expr)
	case *ast.RelationalOpExpr:
		return isPureConstRelationalExpr(ex)
	case *ast.LogicalOpExpr:
		return isPureConstScalarExpr(ex.Lhs) && isPureConstScalarExpr(ex.Rhs)
	default:
		return false
	}
}

func isPureConstRelationalExpr(ex *ast.RelationalOpExpr) bool {
	switch ex.Operator {
	case "==", "~=":
		return isPureConstScalarExpr(ex.Lhs) && isPureConstScalarExpr(ex.Rhs)
	case "<", "<=", ">", ">=":
		return (isConstNumExpr(ex.Lhs) && isConstNumExpr(ex.Rhs)) ||
			(isConstStringExpr(ex.Lhs) && isConstStringExpr(ex.Rhs))
	default:
		return false
	}
}

func exprMayObserveLocal(context *funcContext, expr ast.Expr, targetReg int) bool {
	if expr == nil {
		return false
	}
	switch ex := expr.(type) {
	case *ast.NilExpr, *ast.FalseExpr, *ast.TrueExpr, *ast.NumberExpr, *ast.StringExpr, *constLValueExpr, *ast.FunctionExpr:
		return false
	case *ast.IdentExpr:
		if getIdentRefType(context, context, ex) == ecLocal {
			return context.FindLocalVar(ex.Value) == targetReg
		}
		return true
	case *ast.UnaryNotOpExpr:
		return exprMayObserveLocal(context, ex.Expr, targetReg)
	case *ast.UnaryMinusOpExpr, *ast.ArithmeticOpExpr:
		return !isConstNumExpr(ex)
	case *ast.UnaryLenOpExpr:
		return !isConstStringExpr(ex.Expr)
	case *ast.StringConcatOpExpr:
		return !isConstConcatExpr(ex)
	case *ast.RelationalOpExpr:
		return !isPureConstRelationalExpr(ex)
	case *ast.LogicalOpExpr:
		return exprMayObserveLocal(context, ex.Lhs, targetReg) || exprMayObserveLocal(context, ex.Rhs, targetReg)
	case *ast.TableExpr:
		for _, f := range ex.Fields {
			if f.Key != nil {
				switch kx := f.Key.(type) {
				case *ast.StringExpr, *ast.TrueExpr, *ast.FalseExpr:
				case *ast.NumberExpr:
					if num, err := parseNumber(kx.Value); err != nil || math.IsNaN(float64(num)) {
						return true
					}
				default:
					return true
				}
			}
			if exprMayObserveLocal(context, f.Value, targetReg) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func canDirectAssignLocal(context *funcContext, stmt *ast.AssignStmt, idx int, targetReg int) bool {
	for j, lhs := range stmt.Lhs {
		if j == idx {
			continue
		}
		switch st := lhs.(type) {
		case *ast.IdentExpr:
			lt := getIdentRefType(context, context, st)
			if lt == ecLocal {
				if context.FindLocalVar(st.Value) == targetReg {
					return false
				}
			} else if j > idx {
				return false
			}
		default:
			if j > idx {
				return false
			}
		}
	}
	for j := idx + 1; j < len(stmt.Rhs); j++ {
		if exprMayObserveLocal(context, stmt.Rhs[j], targetReg) {
			return false
		}
	}
	return true
}

func compileAssignStmtLeft(context *funcContext, stmt *ast.AssignStmt) (int, []*assigncontext) { // {{{
	reg := context.RegTop()
	single := len(stmt.Lhs) == 1 && len(stmt.Rhs) == 1
	acs := make([]*assigncontext, 0, len(stmt.Lhs))
	for i, lhs := range stmt.Lhs {
		switch st := lhs.(type) {
		case *ast.IdentExpr:
			identtype := getIdentRefType(context, context, st)
			ec := &expcontext{identtype, regNotDefined, 0}
			switch identtype {
			case ecGlobal:
				context.ConstIndex(LString(st.Value))
			case ecUpvalue:
				context.Upvalues.RegisterUnique(st.Value)
			case ecLocal:
				targetReg := context.FindLocalVar(st.Value)
				if single || canDirectAssignLocal(context, stmt, i, targetReg) {
					ec.reg = targetReg
				}
			}
			acs = append(acs, &assigncontext{ec, 0, 0, false, false})
		case *ast.AttrGetExpr:
			ac := &assigncontext{&expcontext{ecTable, regNotDefined, 0}, 0, 0, false, false}
			if single {
				compileExprWithMVPropagation(context, st.Object, &reg, &ac.ec.reg)
			} else if id, ok := st.Object.(*ast.IdentExpr); ok &&
				getIdentRefType(context, context, id) == ecLocal &&
				!lhsAssignsLocal(context, stmt.Lhs[i+1:], context.FindLocalVar(id.Value)) {
				ac.ec.reg = context.FindLocalVar(id.Value)
			} else {
				ac.ec.reg = reg
				reg += compileExpr(context, reg, st.Object, ecnone(0))
			}
			switch kex := st.Key.(type) {
			case *ast.StringExpr:
				ac.keyks = true
				cindex := context.ConstIndex(LString(kex.Value))
				if cindex <= opMaxIndexRk {
					ac.keyrk = opRkAsk(cindex)
				} else {
					ac.keyrk = reg
					context.Code.AddABx(OP_LOADK, reg, cindex, sline(kex))
					reg++
				}
			case *ast.NumberExpr:
				num, err := parseNumber(kex.Value)
				if err != nil {
					num = LNumber(math.NaN())
				}
				cindex := context.ConstIndex(num)
				if cindex <= opMaxIndexRk {
					ac.keyrk = opRkAsk(cindex)
				} else {
					ac.keyrk = reg
					context.Code.AddABx(OP_LOADK, reg, cindex, sline(kex))
					reg++
				}
			default:
				ac.keyrk = reg
				reg += compileExpr(context, reg, st.Key, ecnone(0))
			}
			acs = append(acs, ac)

		default:
			panic("invalid left expression.")
		}
	}
	return reg, acs
} // }}}

func compileAssignStmtRight(context *funcContext, stmt *ast.AssignStmt, reg int, acs []*assigncontext) (int, []*assigncontext) { // {{{
	lennames := len(stmt.Lhs)
	lenexprs := len(stmt.Rhs)
	single := lennames == 1 && lenexprs == 1
	namesassigned := 0

	for namesassigned < lennames {
		ac := acs[namesassigned]
		ec := ac.ec
		var expr ast.Expr = nil
		if namesassigned >= lenexprs {
			expr = &ast.NilExpr{}
			expr.SetLine(sline(stmt.Lhs[namesassigned]))
			expr.SetLastLine(eline(stmt.Lhs[namesassigned]))
		} else if isVarArgReturnExpr(stmt.Rhs[namesassigned]) && (lenexprs-namesassigned-1) <= 0 {
			varargopt := lennames - namesassigned - 1
			regstart := reg
			reginc := compileExpr(context, reg, stmt.Rhs[namesassigned], ecnone(varargopt))
			reg += reginc
			for i := namesassigned; i < namesassigned+int(reginc); i++ {
				acs[i].needmove = true
				acs[i].valuerk = regstart + (i - namesassigned)
			}
			namesassigned = lennames
			continue
		}

		if expr == nil {
			expr = stmt.Rhs[namesassigned]
		}
		idx := reg
		reginc := compileExpr(context, reg, expr, ec)
		if ec.ctype == ecTable {
			if single {
				if _, ok := expr.(*ast.LogicalOpExpr); !ok {
					context.Code.PropagateKMV(context.RegTop(), &ac.valuerk, &reg, reginc)
				} else {
					ac.valuerk = idx
					reg += reginc
				}
			} else {
				switch expr.(type) {
				case *ast.StringExpr, *ast.NumberExpr, *constLValueExpr:
					lastinst := context.Code.Last()
					if opGetOpCode(lastinst) == OP_LOADK && opGetArgA(lastinst) >= context.RegTop() {
						if cindex := opGetArgBx(lastinst); cindex <= opMaxIndexRk {
							context.Code.Pop()
							ac.valuerk = opRkAsk(cindex)
							break
						}
					}
					ac.valuerk = idx
					reg += reginc
				default:
					ac.valuerk = idx
					reg += reginc
				}
			}
		} else if ec.ctype == ecLocal && ec.reg != regNotDefined {
			ac.needmove = false
		} else {
			ac.needmove = reginc > 0
			ac.valuerk = idx
			if reginc > 0 {
				reg += reginc
			}
		}
		namesassigned += 1
	}

	rightreg := reg - 1

	// extra right exprs
	for i := namesassigned; i < lenexprs; i++ {
		varargopt := -1
		if i != lenexprs-1 {
			varargopt = 0
		}
		reg += compileExpr(context, reg, stmt.Rhs[i], ecnone(varargopt))
	}
	return rightreg, acs
} // }}}

func compileAssignStmt(context *funcContext, stmt *ast.AssignStmt) { // {{{
	code := context.Code
	lennames := len(stmt.Lhs)
	reg, acs := compileAssignStmtLeft(context, stmt)
	_, acs = compileAssignStmtRight(context, stmt, reg, acs)

	for i := lennames - 1; i >= 0; i-- {
		ex := stmt.Lhs[i]
		switch acs[i].ec.ctype {
		case ecLocal:
			if acs[i].needmove {
				code.AddABC(OP_MOVE, context.FindLocalVar(ex.(*ast.IdentExpr).Value), acs[i].valuerk, 0, sline(ex))
			}
		case ecGlobal:
			code.AddABx(OP_SETGLOBAL, acs[i].valuerk, context.ConstIndex(LString(ex.(*ast.IdentExpr).Value)), sline(ex))
		case ecUpvalue:
			code.AddABC(OP_SETUPVAL, acs[i].valuerk, context.Upvalues.RegisterUnique(ex.(*ast.IdentExpr).Value), 0, sline(ex))
		case ecTable:
			opcode := OP_SETTABLE
			if acs[i].keyks {
				opcode = OP_SETTABLEKS
			}
			code.AddABC(opcode, acs[i].ec.reg, acs[i].keyrk, acs[i].valuerk, sline(ex))
		}
	}
} // }}}

func compileRegAssignment(context *funcContext, names []string, exprs []ast.Expr, reg int, nvars int, line int) { // {{{
	lennames := len(names)
	lenexprs := len(exprs)
	namesassigned := 0
	ec := &expcontext{}

	for namesassigned < lennames && namesassigned < lenexprs {
		if isVarArgReturnExpr(exprs[namesassigned]) && (lenexprs-namesassigned-1) <= 0 {

			varargopt := nvars - namesassigned
			ecupdate(ec, ecVararg, reg, varargopt-1)
			compileExpr(context, reg, exprs[namesassigned], ec)
			reg += varargopt
			namesassigned = lennames
		} else {
			ecupdate(ec, ecLocal, reg, 0)
			compileExpr(context, reg, exprs[namesassigned], ec)
			reg += 1
			namesassigned += 1
		}
	}

	// extra left names
	if lennames > namesassigned {
		restleft := lennames - namesassigned - 1
		context.Code.AddLoadNil(reg, reg+restleft, line)
		reg += restleft
	}

	// extra right exprs
	for i := namesassigned; i < lenexprs; i++ {
		varargopt := -1
		if i != lenexprs-1 {
			varargopt = 0
		}
		ecupdate(ec, ecNone, reg, varargopt)
		reg += compileExpr(context, reg, exprs[i], ec)
	}
} // }}}

func compileLocalAssignStmt(context *funcContext, stmt *ast.LocalAssignStmt) { // {{{
	reg := context.RegTop()
	if len(stmt.Names) == 1 && len(stmt.Exprs) == 1 {
		if _, ok := stmt.Exprs[0].(*ast.FunctionExpr); ok {
			context.RegisterLocalVar(stmt.Names[0])
			compileRegAssignment(context, stmt.Names, stmt.Exprs, reg, len(stmt.Names), sline(stmt))
			return
		}
	}

	compileRegAssignment(context, stmt.Names, stmt.Exprs, reg, len(stmt.Names), sline(stmt))
	for _, name := range stmt.Names {
		context.RegisterLocalVar(name)
	}
} // }}}

func compileReturnStmt(context *funcContext, stmt *ast.ReturnStmt) { // {{{
	lenexprs := len(stmt.Exprs)
	code := context.Code
	reg := context.RegTop()
	a := reg
	lastisvaarg := false

	if lenexprs == 1 {
		switch ex := stmt.Exprs[0].(type) {
		case *ast.IdentExpr:
			if idx := context.FindLocalVar(ex.Value); idx > -1 {
				code.AddABC(OP_RETURN, idx, 2, 0, sline(stmt))
				return
			}
		case *ast.FuncCallExpr:
			if ex.AdjustRet { // return (func())
				reg += compileExpr(context, reg, ex, ecnone(0))
				code.AddABC(OP_RETURN, a, 2, 0, sline(stmt))
				return
			}
			reg += compileExpr(context, reg, ex, ecnone(-2))
			code.SetOpCode(code.LastPC(), OP_TAILCALL)
			code.AddABC(OP_RETURN, a, 0, 0, sline(stmt))
			return
		}
	}

	for i, expr := range stmt.Exprs {
		if i == lenexprs-1 && isVarArgReturnExpr(expr) {
			compileExpr(context, reg, expr, ecnone(-2))
			lastisvaarg = true
		} else {
			reg += compileExpr(context, reg, expr, ecnone(0))
		}
	}
	count := reg - a + 1
	if lastisvaarg {
		count = 0
	}
	context.Code.AddABC(OP_RETURN, a, count, 0, sline(stmt))
} // }}}

func compileIfStmt(context *funcContext, stmt *ast.IfStmt) { // {{{
	thenlabel := context.NewLabel()
	elselabel := context.NewLabel()
	endlabel := context.NewLabel()

	compileBranchCondition(context, context.RegTop(), stmt.Condition, thenlabel, elselabel, false)
	context.SetLabelPc(thenlabel, context.Code.LastPC())
	compileBlock(context, stmt.Then)
	if len(stmt.Else) > 0 {
		context.Code.AddASbx(OP_JMP, 0, endlabel, sline(stmt))
	}
	context.SetLabelPc(elselabel, context.Code.LastPC())
	if len(stmt.Else) > 0 {
		compileBlock(context, stmt.Else)
		context.SetLabelPc(endlabel, context.Code.LastPC())
	}

} // }}}

func compileBranchCondition(context *funcContext, reg int, expr ast.Expr, thenlabel, elselabel int, hasnextcond bool) { // {{{
	// TODO folding constants?
	code := context.Code
	flip := 0
	jumplabel := elselabel
	if hasnextcond {
		flip = 1
		jumplabel = thenlabel
	}

	switch ex := expr.(type) {
	case *ast.FalseExpr, *ast.NilExpr:
		if !hasnextcond {
			code.AddASbx(OP_JMP, 0, elselabel, sline(expr))
			return
		}
	case *ast.TrueExpr, *ast.NumberExpr, *ast.StringExpr:
		if !hasnextcond {
			return
		}
	case *ast.UnaryNotOpExpr:
		compileBranchCondition(context, reg, ex.Expr, elselabel, thenlabel, !hasnextcond)
		return
	case *ast.LogicalOpExpr:
		switch ex.Operator {
		case "and":
			nextcondlabel := context.NewLabel()
			compileBranchCondition(context, reg, ex.Lhs, nextcondlabel, elselabel, false)
			context.SetLabelPc(nextcondlabel, context.Code.LastPC())
			compileBranchCondition(context, reg, ex.Rhs, thenlabel, elselabel, hasnextcond)
		case "or":
			nextcondlabel := context.NewLabel()
			compileBranchCondition(context, reg, ex.Lhs, thenlabel, nextcondlabel, true)
			context.SetLabelPc(nextcondlabel, context.Code.LastPC())
			compileBranchCondition(context, reg, ex.Rhs, thenlabel, elselabel, hasnextcond)
		}
		return
	case *ast.RelationalOpExpr:
		compileRelationalOpExprAux(context, reg, ex, flip, jumplabel)
		return
	}

	a := reg
	compileExprWithMVPropagation(context, expr, &reg, &a)
	code.AddABC(OP_TEST, a, 0, 0^flip, sline(expr))
	code.AddASbx(OP_JMP, 0, jumplabel, sline(expr))
} // }}}

func compileWhileStmt(context *funcContext, stmt *ast.WhileStmt) { // {{{
	thenlabel := context.NewLabel()
	elselabel := context.NewLabel()
	condlabel := context.NewLabel()

	context.SetLabelPc(condlabel, context.Code.LastPC())
	compileBranchCondition(context, context.RegTop(), stmt.Condition, thenlabel, elselabel, false)
	context.SetLabelPc(thenlabel, context.Code.LastPC())
	context.EnterBlock(elselabel, stmt)
	compileChunk(context, stmt.Stmts, false)
	context.CloseUpvalues()
	context.Code.AddASbx(OP_JMP, 0, condlabel, eline(stmt))
	context.LeaveBlock()
	context.SetLabelPc(elselabel, context.Code.LastPC())
} // }}}

func compileRepeatStmt(context *funcContext, stmt *ast.RepeatStmt) { // {{{
	initlabel := context.NewLabel()
	thenlabel := context.NewLabel()
	elselabel := context.NewLabel()

	context.SetLabelPc(initlabel, context.Code.LastPC())
	context.SetLabelPc(elselabel, context.Code.LastPC())
	context.EnterBlock(thenlabel, stmt)
	compileChunk(context, stmt.Stmts, true)
	compileBranchCondition(context, context.RegTop(), stmt.Condition, thenlabel, elselabel, false)

	context.SetLabelPc(thenlabel, context.Code.LastPC())
	n := context.LeaveBlock()

	if n > -1 {
		label := context.NewLabel()
		context.Code.AddASbx(OP_JMP, 0, label, eline(stmt))
		context.SetLabelPc(elselabel, context.Code.LastPC())
		context.Code.AddABC(OP_CLOSE, n, 0, 0, eline(stmt))
		context.Code.AddASbx(OP_JMP, 0, initlabel, eline(stmt))
		context.SetLabelPc(label, context.Code.LastPC())
	}

} // }}}

func compileBreakStmt(context *funcContext, stmt *ast.BreakStmt) { // {{{
	needClose := false
	for block := context.Block; block != nil; block = block.Parent {
		if block.RefUpvalue {
			needClose = true
		}
		if label := block.BreakLabel; label != labelNoJump {
			if needClose {
				context.Code.AddABC(OP_CLOSE, block.Parent.LocalVars.LastIndex(), 0, 0, sline(stmt))
			}
			context.Code.AddASbx(OP_JMP, 0, label, sline(stmt))
			return
		}
	}
	raiseCompileError(context, sline(stmt), "no loop to break")
} // }}}

func compileFuncDefStmt(context *funcContext, stmt *ast.FuncDefStmt) { // {{{
	if stmt.Name.Func == nil {
		reg := context.RegTop()
		var treg, kreg int
		compileExprWithMVPropagation(context, stmt.Name.Receiver, &reg, &treg)
		kreg = loadRk(context, &reg, stmt.Func, LString(stmt.Name.Method))
		compileExpr(context, reg, stmt.Func, ecfuncdef)
		context.Code.AddABC(OP_SETTABLEKS, treg, kreg, reg, sline(stmt.Name.Receiver))
	} else {
		astmt := &ast.AssignStmt{Lhs: []ast.Expr{stmt.Name.Func}, Rhs: []ast.Expr{stmt.Func}}
		astmt.SetLine(sline(stmt.Func))
		astmt.SetLastLine(eline(stmt.Func))
		compileAssignStmt(context, astmt)
	}
} // }}}

func compileNumberForStmt(context *funcContext, stmt *ast.NumberForStmt) { // {{{
	code := context.Code
	endlabel := context.NewLabel()
	ec := &expcontext{}

	context.EnterBlock(endlabel, stmt)
	reg := context.RegTop()
	rindex := context.RegisterLocalVar("(for index)")
	ecupdate(ec, ecLocal, rindex, 0)
	compileExpr(context, reg, stmt.Init, ec)

	reg = context.RegTop()
	rlimit := context.RegisterLocalVar("(for limit)")
	ecupdate(ec, ecLocal, rlimit, 0)
	compileExpr(context, reg, stmt.Limit, ec)

	reg = context.RegTop()
	rstep := context.RegisterLocalVar("(for step)")
	stepExpr := stmt.Step
	if stepExpr == nil {
		stepExpr = &ast.NumberExpr{Value: "1"}
		stepExpr.SetLine(sline(stmt.Init))
	}
	ecupdate(ec, ecLocal, rstep, 0)
	compileExpr(context, reg, stepExpr, ec)

	code.AddASbx(OP_FORPREP, rindex, 0, sline(stmt))

	context.RegisterLocalVar(stmt.Name)

	bodypc := code.LastPC()
	compileChunk(context, stmt.Stmts, false)

	context.LeaveBlock()

	flpc := code.LastPC()
	fwd := flpc - bodypc
	back := bodypc - (flpc + 1)
	if fwd > opMaxArgSbx || back < -opMaxArgSbx {
		raiseCompileError(context, sline(stmt), "control structure too long")
	}
	code.AddASbx(OP_FORLOOP, rindex, back, sline(stmt))

	context.SetLabelPc(endlabel, code.LastPC())
	code.SetSbx(bodypc, fwd)

} // }}}

func compileGenericForStmt(context *funcContext, stmt *ast.GenericForStmt) { // {{{
	code := context.Code
	endlabel := context.NewLabel()
	bodylabel := context.NewLabel()
	fllabel := context.NewLabel()
	nnames := len(stmt.Names)

	context.EnterBlock(endlabel, stmt)
	rgen := context.RegisterLocalVar("(for generator)")
	context.RegisterLocalVar("(for state)")
	context.RegisterLocalVar("(for control)")

	compileRegAssignment(context, []string{"(for generator)", "(for state)", "(for control)"}, stmt.Exprs, context.RegTop()-3, 3, sline(stmt))

	code.AddASbx(OP_JMP, 0, fllabel, sline(stmt))

	for _, name := range stmt.Names {
		context.RegisterLocalVar(name)
	}

	context.SetLabelPc(bodylabel, code.LastPC())
	compileChunk(context, stmt.Stmts, false)

	context.LeaveBlock()

	context.SetLabelPc(fllabel, code.LastPC())
	code.AddABC(OP_TFORLOOP, rgen, 0, nnames, sline(stmt))
	code.AddASbx(OP_JMP, 0, bodylabel, sline(stmt))

	context.SetLabelPc(endlabel, code.LastPC())
} // }}}

func compileLabelStmt(context *funcContext, stmt *ast.LabelStmt, isLastStmt bool) { // {{{
	labelId := context.NewLabel()
	label := newLabelDesc(labelId, stmt.Name, context.Code.LastPC(), sline(stmt), context.BlockLocalVarsCount())
	context.AddNamedLabel(label)
	if isLastStmt {
		label.SetNumActiveLocalVars(context.Block.Parent.LocalVarsCount())
	}
	context.ResolveForwardGoto(label)
} // }}}

func compileGotoStmt(context *funcContext, stmt *ast.GotoStmt) { // {{{
	context.Code.AddABC(OP_CLOSE, 0, 0, 0, sline(stmt))
	context.Code.AddASbx(OP_JMP, 0, labelNoJump, sline(stmt))
	label := newLabelDesc(-1, stmt.Label, context.Code.LastPC(), sline(stmt), context.BlockLocalVarsCount())
	context.AddUnresolvedGoto(label)
	context.FindLabel(context.Block, label, context.gotosCount-1)
} // }}}

func compileExpr(context *funcContext, reg int, expr ast.Expr, ec *expcontext) int { // {{{
	code := context.Code
	sreg := savereg(ec, reg)
	sused := 1
	if sreg < reg {
		sused = 0
	}

	switch ex := expr.(type) {
	case *ast.StringExpr:
		code.AddABx(OP_LOADK, sreg, context.ConstIndex(LString(ex.Value)), sline(ex))
		return sused
	case *ast.NumberExpr:
		num, err := parseNumber(ex.Value)
		if err != nil {
			num = LNumber(math.NaN())
		}
		code.AddABx(OP_LOADK, sreg, context.ConstIndex(num), sline(ex))
		return sused
	case *constLValueExpr:
		code.AddABx(OP_LOADK, sreg, context.ConstIndex(ex.Value), sline(ex))
		return sused
	case *ast.NilExpr:
		code.AddLoadNil(sreg, sreg, sline(ex))
		return sused
	case *ast.FalseExpr:
		code.AddABC(OP_LOADBOOL, sreg, 0, 0, sline(ex))
		return sused
	case *ast.TrueExpr:
		code.AddABC(OP_LOADBOOL, sreg, 1, 0, sline(ex))
		return sused
	case *ast.IdentExpr:
		switch getIdentRefType(context, context, ex) {
		case ecGlobal:
			code.AddABx(OP_GETGLOBAL, sreg, context.ConstIndex(LString(ex.Value)), sline(ex))
		case ecUpvalue:
			code.AddABC(OP_GETUPVAL, sreg, context.Upvalues.RegisterUnique(ex.Value), 0, sline(ex))
		case ecLocal:
			b := context.FindLocalVar(ex.Value)
			code.AddABC(OP_MOVE, sreg, b, 0, sline(ex))
		}
		return sused
	case *ast.Comma3Expr:
		if context.Proto.IsVarArg == 0 {
			raiseCompileError(context, sline(ex), "cannot use '...' outside a vararg function")
		}
		context.Proto.IsVarArg &= ^VarArgNeedsArg
		code.AddABC(OP_VARARG, sreg, 2+ec.varargopt, 0, sline(ex))
		if context.RegTop() > (sreg+2+ec.varargopt) || ec.varargopt < -1 {
			return 0
		}
		return (sreg + 1 + ec.varargopt) - reg
	case *ast.AttrGetExpr:
		a := sreg
		b := reg
		compileExprWithMVPropagation(context, ex.Object, &reg, &b)
		c := reg
		compileExprWithKMVPropagation(context, ex.Key, &reg, &c)
		opcode := OP_GETTABLE
		if keyStr, ok := ex.Key.(*ast.StringExpr); ok {
			opcode = OP_GETTABLEKS
			if !opIsK(c) {
				// Preserve the LOADK slot write (e.g. generic-for hidden slots visible to
				// debug.getlocal) while still encoding the RK constant so GETTABLEKS hits IC.
				if last := code.Last(); opGetOpCode(last) == OP_LOADK && opGetArgA(last) == c {
					if cindex := opGetArgBx(last); cindex <= opMaxIndexRk {
						c = opRkAsk(cindex)
					}
				}
			} else if a == b && code.pc > 0 {
				if ident, isIdent := ex.Object.(*ast.IdentExpr); isIdent &&
					getIdentRefType(context, context, ident) == ecGlobal &&
					sline(ident) == sline(keyStr) &&
					code.lines[code.LastPC()] == sline(ex) {
					if last := code.Last(); opGetOpCode(last) == OP_GETGLOBAL && opGetArgA(last) == a {
						code.SetOpCode(code.LastPC(), OP_GETGLOBALKS)
					}
				}
			}
		}
		code.AddABC(opcode, a, b, c, sline(ex))
		return sused
	case *ast.TableExpr:
		compileTableExpr(context, reg, ex, ec)
		return 1
	case *ast.ArithmeticOpExpr:
		compileArithmeticOpExpr(context, reg, ex, ec)
		return sused
	case *ast.StringConcatOpExpr:
		compileStringConcatOpExpr(context, reg, ex, ec)
		return sused
	case *ast.UnaryMinusOpExpr, *ast.UnaryNotOpExpr, *ast.UnaryLenOpExpr:
		compileUnaryOpExpr(context, reg, ex, ec)
		return sused
	case *ast.RelationalOpExpr:
		compileRelationalOpExpr(context, reg, ex, ec)
		return sused
	case *ast.LogicalOpExpr:
		compileLogicalOpExpr(context, reg, ex, ec)
		return sused
	case *ast.FuncCallExpr:
		return compileFuncCallExpr(context, reg, ex, ec)
	case *ast.FunctionExpr:
		childcontext := newFuncContext(context.Proto.SourceName, context)
		compileFunctionExpr(childcontext, ex, ec)
		protono := len(context.Proto.FunctionPrototypes)
		context.Proto.FunctionPrototypes = append(context.Proto.FunctionPrototypes, childcontext.Proto)
		code.AddABx(OP_CLOSURE, sreg, protono, sline(ex))
		for _, upvalue := range childcontext.Upvalues.List() {
			localidx, block := context.FindLocalVarAndBlock(upvalue.Name)
			if localidx > -1 {
				code.AddABC(OP_MOVE, 0, localidx, 0, sline(ex))
				block.RefUpvalue = true
			} else {
				upvalueidx := context.Upvalues.Find(upvalue.Name)
				if upvalueidx < 0 {
					upvalueidx = context.Upvalues.RegisterUnique(upvalue.Name)
				}
				code.AddABC(OP_GETUPVAL, 0, upvalueidx, 0, sline(ex))
			}
		}
		return sused
	default:
		panic(fmt.Sprintf("expr %v not implemented.", reflect.TypeOf(ex).Elem().Name()))
	}

} // }}}

func compileExprWithPropagation(context *funcContext, expr ast.Expr, reg *int, save *int, propergator func(int, *int, *int, int)) { // {{{
	reginc := compileExpr(context, *reg, expr, ecnone(0))
	if _, ok := expr.(*ast.LogicalOpExpr); ok {
		*save = *reg
		*reg = *reg + reginc
	} else {
		propergator(context.RegTop(), save, reg, reginc)
	}
} // }}}

func compileExprWithKMVPropagation(context *funcContext, expr ast.Expr, reg *int, save *int) { // {{{
	compileExprWithPropagation(context, expr, reg, save, context.Code.PropagateKMV)
} // }}}

func compileExprWithMVPropagation(context *funcContext, expr ast.Expr, reg *int, save *int) { // {{{
	compileExprWithPropagation(context, expr, reg, save, context.Code.PropagateMV)
} // }}}

func constFold(exp ast.Expr) ast.Expr { // {{{
	switch expr := exp.(type) {
	case *ast.ArithmeticOpExpr:
		lvalue, lisconst := lnumberValue(constFold(expr.Lhs))
		rvalue, risconst := lnumberValue(constFold(expr.Rhs))
		if lisconst && risconst {
			switch expr.Operator {
			case "+":
				return &constLValueExpr{Value: lvalue + rvalue}
			case "-":
				return &constLValueExpr{Value: lvalue - rvalue}
			case "*":
				return &constLValueExpr{Value: lvalue * rvalue}
			case "/":
				return &constLValueExpr{Value: lvalue / rvalue}
			case "%":
				return &constLValueExpr{Value: luaModulo(lvalue, rvalue)}
			case "^":
				return &constLValueExpr{Value: LNumber(math.Pow(float64(lvalue), float64(rvalue)))}
			default:
				panic(fmt.Sprintf("unknown binop: %v", expr.Operator))
			}
		} else {
			return expr
		}
	case *ast.UnaryMinusOpExpr:
		if value, ok := lnumberValue(constFold(expr.Expr)); ok {
			return &constLValueExpr{Value: LNumber(-value)}
		}
		return expr
	default:

		return exp
	}
} // }}}

func compileFunctionExpr(context *funcContext, funcexpr *ast.FunctionExpr, ec *expcontext) { // {{{
	context.Proto.LineDefined = sline(funcexpr)
	context.Proto.LastLineDefined = eline(funcexpr)
	if len(funcexpr.ParList.Names) > maxRegisters {
		raiseCompileError(context, context.Proto.LineDefined, "register overflow")
	}
	context.Proto.NumParameters = uint8(len(funcexpr.ParList.Names))
	if ec.ctype == ecMethod {
		context.Proto.NumParameters += 1
		context.RegisterLocalVar("self")
	}
	for _, name := range funcexpr.ParList.Names {
		context.RegisterLocalVar(name)
	}
	if funcexpr.ParList.HasVargs {
		if CompatVarArg {
			context.Proto.IsVarArg = VarArgHasArg | VarArgNeedsArg
			if context.Parent != nil {
				context.RegisterLocalVar("arg")
			}
		}
		context.Proto.IsVarArg |= VarArgIsVarArg
	}

	compileChunk(context, funcexpr.Stmts, false)

	context.Code.AddABC(OP_RETURN, 0, 1, 0, eline(funcexpr))
	context.EndScope()
	context.CheckUnresolvedGoto()
	context.Proto.Code = context.Code.List()
	context.Proto.DbgSourcePositions = context.Code.PosList()
	context.Proto.DbgUpvalues = context.Upvalues.Names()
	if len(context.Proto.DbgUpvalues) > opMaxArgsA {
		raiseCompileError(context, context.Proto.LineDefined, "too many upvalues")
	}
	context.Proto.NumUpvalues = uint8(len(context.Proto.DbgUpvalues))
	for _, clv := range context.Proto.Constants {
		sv := ""
		var h uint32
		var nv LNumber
		kv := valFromLValue(clv)
		switch v := clv.(type) {
		case LString:
			sv = string(v)
			h = hashString(sv)
		case LNumber:
			nv = kv.number()
		}
		context.Proto.stringConstants = append(context.Proto.stringConstants, sv)
		context.Proto.strConstHashes = append(context.Proto.strConstHashes, h)
		context.Proto.numConstants = append(context.Proto.numConstants, nv)
		context.Proto.kvals = append(context.Proto.kvals, kv)
	}
	context.Proto.initRecordSpecs(context.shapeIntern)
	patchCode(context)
	context.Proto.initRecordInits()
	context.Proto.icID = atomic.AddUint64(&globalProtoICID, 1)
	context.Proto.cacheReady = 1
} // }}}

func recordConstValue(expr ast.Expr) (LValue, int, bool) {
	switch e := expr.(type) {
	case *ast.NilExpr:
		return nil, recConstNil, true
	case *ast.FalseExpr:
		return nil, recConstFalse, true
	case *ast.TrueExpr:
		return nil, recConstTrue, true
	case *ast.StringExpr:
		return LString(e.Value), 0, true
	case *ast.NumberExpr, *ast.UnaryMinusOpExpr, *ast.ArithmeticOpExpr:
		folded := constFold(expr)
		if num, ok := lnumberValue(folded); ok && !math.IsNaN(float64(num)) {
			return num, 0, true
		}
	case *constLValueExpr:
		switch v := e.Value.(type) {
		case LString:
			return v, 0, true
		case LNumber:
			if !math.IsNaN(float64(v)) {
				return v, 0, true
			}
		}
	}
	return nil, 0, false
}

// recordValuePureNonReentrant returns (maxRegs, true) only when expr is
// statically guaranteed not to invoke any Lua function or metamethod
// (no __index, __add, __unm, __len, __concat, or global lookup).
func recordValuePureNonReentrant(context *funcContext, expr ast.Expr, depth int) (int, bool) {
	if depth > 16 {
		return 0, false
	}
	switch e := expr.(type) {
	case *ast.NilExpr, *ast.TrueExpr, *ast.FalseExpr, *ast.NumberExpr, *ast.StringExpr, *constLValueExpr:
		return 1, true
	case *ast.IdentExpr:
		if getIdentRefType(context, context, e) == ecGlobal {
			return 0, false
		}
		return 1, true
	case *ast.TableExpr:
		if len(e.Fields) == 0 {
			return 1, true
		}
		return 0, false
	case *ast.UnaryNotOpExpr:
		c, ok := recordValuePureNonReentrant(context, e.Expr, depth+1)
		if !ok {
			return 0, false
		}
		return c + 1, true
	case *ast.UnaryMinusOpExpr, *ast.ArithmeticOpExpr:
		if _, _, ok := recordConstValue(expr); ok {
			return 1, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func (fc *funcContext) addRecordLayout(mode RecordMode, keys []string, constIdxs []int) (int, bool) {
	buf := recordLayoutDedupKey(fc.shapeIntern.buf, mode, keys, constIdxs)
	fc.shapeIntern.buf = buf
	if fc.recordLayoutMap != nil {
		if idx, ok := fc.recordLayoutMap[string(buf)]; ok {
			return idx, true
		}
	}
	if len(fc.Proto.RecordLayouts)+fc.reservedLayouts > opMaxArgBx {
		return 0, false
	}
	layoutKeys := make([]string, len(keys))
	copy(layoutKeys, keys)
	var layoutConsts []int
	if mode == recModeConst || mode == recModePartialConst {
		layoutConsts = make([]int, len(constIdxs))
		copy(layoutConsts, constIdxs)
	}
	idx := len(fc.Proto.RecordLayouts)
	fc.Proto.RecordLayouts = append(fc.Proto.RecordLayouts, RecordLayout{
		Keys:      layoutKeys,
		ConstIdxs: layoutConsts,
		Mode:      mode,
	})
	if fc.recordLayoutMap == nil {
		fc.recordLayoutMap = make(map[string]int, 8)
	}
	fc.recordLayoutMap[string(buf)] = idx
	return idx, true
}

func (fc *funcContext) addRecordInit(layoutIdx int, keys []string, slot uint8, keyIdx int) (int, bool) {
	buf := recordInitDedupKey(fc.shapeIntern.buf, keys, slot)
	fc.shapeIntern.buf = buf
	if fc.recordInitMap != nil {
		if idx, ok := fc.recordInitMap[string(buf)]; ok {
			return idx, true
		}
	}
	if len(fc.Proto.RecordInits) > opMaxArgsB {
		return 0, false
	}
	idx := len(fc.Proto.RecordInits)
	fc.Proto.RecordInits = append(fc.Proto.RecordInits, RecordInit{
		LayoutIdx: uint32(layoutIdx),
		KeyIdx:    uint32(keyIdx),
		Slot:      slot,
	})
	if fc.recordInitMap == nil {
		fc.recordInitMap = make(map[string]int, 16)
	}
	fc.recordInitMap[string(buf)] = idx
	return idx, true
}

const (
	recConstNotConst uint8 = iota // contains at least one dynamic field -> try Batch / B2
	recConstCompiled              // compiled as single OP_NEWRECORD (recModeConst)
	recConstFallback              // all-const, but register/layout limit exceeded -> OP_NEWTABLE
)

func tryCompileRecordTableExpr(context *funcContext, reg int, ex *ast.TableExpr, ec *expcontext) bool {
	n := len(ex.Fields)
	if n == 0 || n > maxRecordFields {
		return false
	}
	var keysBuf [maxRecordFields]string
	keys := keysBuf[:n]
	for i, field := range ex.Fields {
		if field.Key == nil {
			return false
		}
		kex, ok := field.Key.(*ast.StringExpr)
		if !ok || len(kex.Value) > maxRecordKeyLen {
			return false
		}
		kv := kex.Value
		for j := 0; j < i; j++ {
			if keys[j] == kv {
				return false
			}
		}
		keys[i] = kv
	}

	// Path A: single-pass all-constant record check & compilation in a noinline leaf helper
	// so keysBuf stays small on the main frame without double-evaluating recordConstValue.
	switch tryCompileRecordTableConst(context, reg, ex, ec, keys) {
	case recConstCompiled:
		return true
	case recConstFallback:
		return false
	}

	// Path B: strictly non-reentrant, small dynamic record literal -> batch OP_NEWRECORD.
	// Capped at maxBatchRecordFields (8) so cold record literals do not bloat NumUsedRegisters.
	batchOK := n <= maxBatchRecordFields
	peakReg := reg + n
	if batchOK {
		for i, field := range ex.Fields {
			cost, ok := recordValuePureNonReentrant(context, field.Value, 0)
			if !ok {
				batchOK = false
				break
			}
			if p := reg + i + cost; p > peakReg {
				peakReg = p
			}
		}
	}
	if batchOK && peakReg <= maxRegisters {
		specIdx, ok := context.addRecordLayout(recModeBatch, keys, nil)
		if !ok {
			return false
		}

		tablereg := reg
		valReg := reg + 1
		for _, field := range ex.Fields {
			compileExpr(context, valReg, field.Value, ecnone(0))
			valReg++
		}
		context.Code.AddABx(OP_NEWRECORD, tablereg, specIdx, sline(ex))
		if shouldmove(ec, tablereg) {
			context.Code.AddABC(OP_MOVE, ec.reg, tablereg, 0, sline(ex))
		}
		return true
	}

	// Path B2: pre-allocate Shape table (pre-filling safe constant prefix when
	// present), then populate remaining fields in exact source order.
	return compileRecordTableB2(context, reg, ex, ec, keys)
}

//go:noinline
func tryCompileRecordTableConst(context *funcContext, reg int, ex *ast.TableExpr, ec *expcontext, keys []string) uint8 {
	n := len(keys)
	var constVals [maxRecordFields]LValue
	var constTags [maxRecordFields]int8
	for i, field := range ex.Fields {
		lv, tag, ok := recordConstValue(field.Value)
		if !ok {
			return recConstNotConst
		}
		constVals[i] = lv
		constTags[i] = int8(tag)
	}
	tablereg := savereg(ec, reg)
	if tablereg > opMaxArgsA {
		return recConstFallback
	}
	var constIdxsBuf [maxRecordFields]int
	constIdxs := constIdxsBuf[:n]
	for i := 0; i < n; i++ {
		if constTags[i] < 0 {
			constIdxs[i] = int(constTags[i])
		} else {
			constIdxs[i] = context.ConstIndex(constVals[i])
		}
	}
	specIdx, ok := context.addRecordLayout(recModeConst, keys, constIdxs)
	if !ok {
		return recConstFallback
	}
	context.Code.AddABx(OP_NEWRECORD, tablereg, specIdx, sline(ex))
	return recConstCompiled
}

//go:noinline
func compileRecordTableB2(context *funcContext, reg int, ex *ast.TableExpr, ec *expcontext, keys []string) bool {
	// Preserves debug.getlocal visibility on any call/metamethod, exact HEAD
	// constant-pool insertion order, and the exact same register peak as OP_NEWTABLE.
	tablereg := reg
	if tablereg > opMaxArgsA {
		return false
	}
	if len(context.Proto.RecordLayouts)+context.reservedLayouts > opMaxArgBx {
		return false
	}
	context.reservedLayouts++
	n := len(keys)
	firstReentrantIdx := n
	for i, field := range ex.Fields {
		if _, ok := recordValuePureNonReentrant(context, field.Value, 0); !ok {
			firstReentrantIdx = i
			break
		}
	}
	// Pass 1: identify prefillable safe constants before firstReentrantIdx without
	// touching context.Proto.Constants so constant-pool ordering stays identical to HEAD.
	var prefillVals [maxRecordFields]LValue
	var prefillTags [maxRecordFields]int8
	for i := 0; i < n; i++ {
		prefillTags[i] = recConstDynamic
	}
	hasNonNilPrefill := false
	for i := 0; i < firstReentrantIdx; i++ {
		lv, tag, ok := recordConstValue(ex.Fields[i].Value)
		if !ok {
			continue
		}
		prefillVals[i] = lv
		prefillTags[i] = int8(tag)
		if tag != recConstNil {
			hasNonNilPrefill = true
		}
	}

	code := context.Code
	code.AddABx(OP_NEWRECORD, tablereg, 0, sline(ex))
	newRecPc := code.LastPC()
	reg++

	type pendingRecordInit struct {
		pc     int32
		keyIdx uint8
		slot   uint8
	}
	var partialConstsBuf [maxRecordFields]int
	var pendingBuf [maxRecordFields]pendingRecordInit
	nPending := 0

	// Pass 2: walk fields in exact source order, registering keys and values in the
	// same sequence as OP_NEWTABLE + OP_SETTABLEKS so RK boundaries never shift.
	for i, field := range ex.Fields {
		if hasNonNilPrefill && prefillTags[i] != recConstDynamic {
			_ = context.ConstIndex(LString(keys[i]))
			if prefillTags[i] < 0 {
				partialConstsBuf[i] = int(prefillTags[i])
			} else {
				partialConstsBuf[i] = context.ConstIndex(prefillVals[i])
			}
			continue
		}
		partialConstsBuf[i] = recConstDynamic
		regorg := reg
		keyIdx := context.ConstIndex(LString(keys[i]))
		if keyIdx <= opMaxIndexRk {
			c := reg
			compileExprWithKMVPropagation(context, field.Value, &reg, &c)
			code.AddABC(OP_INITRECORD, tablereg, 0, c, sline(ex))
			pendingBuf[nPending] = pendingRecordInit{
				pc:     int32(code.LastPC()),
				keyIdx: uint8(keyIdx),
				slot:   uint8(i),
			}
			nPending++
			reg = regorg
			continue
		}
		// High constant key (>255): preserve exact original B2 OP_SETTABLEKS path
		// including temporary key register behavior for debug.getlocal/setlocal.
		b := reg
		code.AddABx(OP_LOADK, b, keyIdx, sline(ex))
		reg++
		c := reg
		compileExprWithKMVPropagation(context, field.Value, &reg, &c)
		code.AddABC(OP_SETTABLEKS, tablereg, b, c, sline(ex))
		reg = regorg
	}

	context.reservedLayouts--
	var specIdx int
	var ok bool
	if hasNonNilPrefill {
		specIdx, ok = context.addRecordLayout(recModePartialConst, keys, partialConstsBuf[:n])
	} else {
		specIdx, ok = context.addRecordLayout(recModeInitEmpty, keys, nil)
	}
	if !ok {
		raiseCompileError(context, sline(ex), "too many record layouts in function")
	}
	code.SetBx(newRecPc, specIdx)
	for j := 0; j < nPending; j++ {
		p := pendingBuf[j]
		if initIdx, ok := context.addRecordInit(specIdx, keys, p.slot, int(p.keyIdx)); ok {
			code.SetB(int(p.pc), initIdx)
		} else {
			// RecordInits saturated (512): rewrite 1-word OP_INITRECORD in place to OP_SETTABLEKS.
			code.SetOpCode(int(p.pc), OP_SETTABLEKS)
			code.SetB(int(p.pc), opRkAsk(int(p.keyIdx)))
		}
	}
	if shouldmove(ec, tablereg) {
		code.AddABC(OP_MOVE, ec.reg, tablereg, 0, sline(ex))
	}
	return true
}

func compileTableExpr(context *funcContext, reg int, ex *ast.TableExpr, ec *expcontext) { // {{{
	if tryCompileRecordTableExpr(context, reg, ex, ec) {
		return
	}
	code := context.Code
	/*
		tablereg := savereg(ec, reg)
		if tablereg == reg {
			reg += 1
		}
	*/
	tablereg := reg
	reg++
	code.AddABC(OP_NEWTABLE, tablereg, 0, 0, sline(ex))
	tablepc := code.LastPC()
	regbase := reg

	arraycount := 0
	hashcount := 0
	pending := 0
	lastvararg := false
	for i, field := range ex.Fields {
		islast := i == len(ex.Fields)-1
		if field.Key == nil {
			if FieldsPerFlush <= 0 {
				raiseCompileError(context, sline(ex), "FieldsPerFlush must be positive")
			}
			if islast && isVarArgReturnExpr(field.Value) {
				reg += compileExpr(context, reg, field.Value, ecnone(-2))
				lastvararg = true
			} else {
				reg += compileExpr(context, reg, field.Value, ecnone(0))
				arraycount += 1
				pending += 1
			}
		} else {
			hashcount += 1
			regorg := reg
			b := reg
			compileExprWithKMVPropagation(context, field.Key, &reg, &b)
			c := reg
			compileExprWithKMVPropagation(context, field.Value, &reg, &c)
			opcode := OP_SETTABLE
			if _, ok := field.Key.(*ast.StringExpr); ok {
				opcode = OP_SETTABLEKS
			}
			code.AddABC(opcode, tablereg, b, c, sline(ex))
			reg = regorg
		}
		if (pending > 0 && (pending == FieldsPerFlush || islast)) || lastvararg {
			reg = regbase
			b := pending
			var c int
			if lastvararg {
				b = 0
				c = arraycount/FieldsPerFlush + 1
			} else {
				c = (arraycount-1)/FieldsPerFlush + 1
			}
			line := field.Value
			if field.Key != nil {
				line = field.Key
			}
			rawC := c
			if c > 511 {
				c = 0
			}
			code.AddABC(OP_SETLIST, tablereg, b, c, sline(line))
			if c == 0 {
				code.Add(uint32(rawC), sline(line))
			}
			pending = 0
		}
	}
	code.SetB(tablepc, int2Fb(arraycount))
	code.SetC(tablepc, int2Fb(hashcount))
	if shouldmove(ec, tablereg) {
		code.AddABC(OP_MOVE, ec.reg, tablereg, 0, sline(ex))
	}
} // }}}

func compileArithmeticOpExpr(context *funcContext, reg int, expr *ast.ArithmeticOpExpr, ec *expcontext) { // {{{
	exp := constFold(expr)
	if ex, ok := exp.(*constLValueExpr); ok {
		exp.SetLine(sline(expr))
		compileExpr(context, reg, ex, ec)
		return
	}
	expr, _ = exp.(*ast.ArithmeticOpExpr)
	a := savereg(ec, reg)
	b := reg
	compileExprWithKMVPropagation(context, expr.Lhs, &reg, &b)
	c := reg
	compileExprWithKMVPropagation(context, expr.Rhs, &reg, &c)

	op := 0
	switch expr.Operator {
	case "+":
		op = OP_ADD
	case "-":
		op = OP_SUB
	case "*":
		op = OP_MUL
	case "/":
		op = OP_DIV
	case "%":
		op = OP_MOD
	case "^":
		op = OP_POW
	}
	context.Code.AddABC(op, a, b, c, sline(expr))
} // }}}

func compileStringConcatOpExpr(context *funcContext, reg int, expr *ast.StringConcatOpExpr, ec *expcontext) { // {{{
	code := context.Code
	crange := 1
	for current := expr.Rhs; current != nil; {
		if ex, ok := current.(*ast.StringConcatOpExpr); ok {
			crange += 1
			current = ex.Rhs
		} else {
			current = nil
		}
	}
	a := savereg(ec, reg)
	basereg := reg
	reg += compileExpr(context, reg, expr.Lhs, ecnone(0))
	reg += compileExpr(context, reg, expr.Rhs, ecnone(0))
	for pc := code.LastPC(); pc != 0 && opGetOpCode(code.At(pc)) == OP_CONCAT; pc-- {
		code.Pop()
	}
	code.AddABC(OP_CONCAT, a, basereg, basereg+crange, sline(expr))
} // }}}

func compileUnaryOpExpr(context *funcContext, reg int, expr ast.Expr, ec *expcontext) { // {{{
	opcode := 0
	code := context.Code
	var operandexpr ast.Expr
	switch ex := expr.(type) {
	case *ast.UnaryMinusOpExpr:
		exp := constFold(ex)
		if lvexpr, ok := exp.(*constLValueExpr); ok {
			exp.SetLine(sline(expr))
			compileExpr(context, reg, lvexpr, ec)
			return
		}
		ex, _ = exp.(*ast.UnaryMinusOpExpr)
		operandexpr = ex.Expr
		opcode = OP_UNM
	case *ast.UnaryNotOpExpr:
		switch ex.Expr.(type) {
		case *ast.TrueExpr:
			code.AddABC(OP_LOADBOOL, savereg(ec, reg), 0, 0, sline(expr))
			return
		case *ast.FalseExpr, *ast.NilExpr:
			code.AddABC(OP_LOADBOOL, savereg(ec, reg), 1, 0, sline(expr))
			return
		default:
			opcode = OP_NOT
			operandexpr = ex.Expr
		}
	case *ast.UnaryLenOpExpr:
		opcode = OP_LEN
		operandexpr = ex.Expr
	}

	a := savereg(ec, reg)
	b := reg
	compileExprWithMVPropagation(context, operandexpr, &reg, &b)
	code.AddABC(opcode, a, b, 0, sline(expr))
} // }}}

func compileRelationalOpExprAux(context *funcContext, reg int, expr *ast.RelationalOpExpr, flip int, label int) { // {{{
	code := context.Code
	b := reg
	compileExprWithKMVPropagation(context, expr.Lhs, &reg, &b)
	c := reg
	compileExprWithKMVPropagation(context, expr.Rhs, &reg, &c)
	switch expr.Operator {
	case "<":
		code.AddABC(OP_LT, 0^flip, b, c, sline(expr))
	case ">":
		code.AddABC(OP_LT, 0^flip, c, b, sline(expr))
	case "<=":
		code.AddABC(OP_LE, 0^flip, b, c, sline(expr))
	case ">=":
		code.AddABC(OP_LE, 0^flip, c, b, sline(expr))
	case "==":
		code.AddABC(OP_EQ, 0^flip, b, c, sline(expr))
	case "~=":
		code.AddABC(OP_EQ, 1^flip, b, c, sline(expr))
	}
	code.AddASbx(OP_JMP, 0, label, sline(expr))
} // }}}

func compileRelationalOpExpr(context *funcContext, reg int, expr *ast.RelationalOpExpr, ec *expcontext) { // {{{
	a := savereg(ec, reg)
	code := context.Code
	jumplabel := context.NewLabel()
	compileRelationalOpExprAux(context, reg, expr, 1, jumplabel)
	code.AddABC(OP_LOADBOOL, a, 0, 1, sline(expr))
	context.SetLabelPc(jumplabel, code.LastPC())
	code.AddABC(OP_LOADBOOL, a, 1, 0, sline(expr))
} // }}}

func compileLogicalOpExpr(context *funcContext, reg int, expr *ast.LogicalOpExpr, ec *expcontext) { // {{{
	a := savereg(ec, reg)
	code := context.Code
	endlabel := context.NewLabel()
	lb := &lblabels{context.NewLabel(), context.NewLabel(), endlabel, false}
	nextcondlabel := context.NewLabel()
	if expr.Operator == "and" {
		compileLogicalOpExprAux(context, reg, expr.Lhs, ec, nextcondlabel, endlabel, false, lb)
		context.SetLabelPc(nextcondlabel, code.LastPC())
		compileLogicalOpExprAux(context, reg, expr.Rhs, ec, endlabel, endlabel, false, lb)
	} else {
		compileLogicalOpExprAux(context, reg, expr.Lhs, ec, endlabel, nextcondlabel, true, lb)
		context.SetLabelPc(nextcondlabel, code.LastPC())
		compileLogicalOpExprAux(context, reg, expr.Rhs, ec, endlabel, endlabel, false, lb)
	}

	if lb.b {
		context.SetLabelPc(lb.f, code.LastPC())
		code.AddABC(OP_LOADBOOL, a, 0, 1, sline(expr))
		context.SetLabelPc(lb.t, code.LastPC())
		code.AddABC(OP_LOADBOOL, a, 1, 0, sline(expr))
	}

	lastinst := code.Last()
	if opGetOpCode(lastinst) == OP_JMP && opGetArgSbx(lastinst) == endlabel {
		code.Pop()
	}

	context.SetLabelPc(endlabel, code.LastPC())
} // }}}

func compileLogicalOpExprAux(context *funcContext, reg int, expr ast.Expr, ec *expcontext, thenlabel, elselabel int, hasnextcond bool, lb *lblabels) { // {{{
	// TODO folding constants?
	code := context.Code
	flip := 0
	jumplabel := elselabel
	if hasnextcond {
		flip = 1
		jumplabel = thenlabel
	}

	switch ex := expr.(type) {
	case *ast.FalseExpr:
		if elselabel == lb.e {
			code.AddASbx(OP_JMP, 0, lb.f, sline(expr))
			lb.b = true
		} else {
			code.AddASbx(OP_JMP, 0, elselabel, sline(expr))
		}
		return
	case *ast.NilExpr:
		if elselabel == lb.e {
			compileExpr(context, reg, expr, ec)
			code.AddASbx(OP_JMP, 0, lb.e, sline(expr))
		} else {
			code.AddASbx(OP_JMP, 0, elselabel, sline(expr))
		}
		return
	case *ast.TrueExpr:
		if thenlabel == lb.e {
			code.AddASbx(OP_JMP, 0, lb.t, sline(expr))
			lb.b = true
		} else {
			code.AddASbx(OP_JMP, 0, thenlabel, sline(expr))
		}
		return
	case *ast.NumberExpr, *ast.StringExpr:
		if thenlabel == lb.e {
			compileExpr(context, reg, expr, ec)
			code.AddASbx(OP_JMP, 0, lb.e, sline(expr))
		} else {
			code.AddASbx(OP_JMP, 0, thenlabel, sline(expr))
		}
		return
	case *ast.LogicalOpExpr:
		switch ex.Operator {
		case "and":
			nextcondlabel := context.NewLabel()
			compileLogicalOpExprAux(context, reg, ex.Lhs, ec, nextcondlabel, elselabel, false, lb)
			context.SetLabelPc(nextcondlabel, context.Code.LastPC())
			compileLogicalOpExprAux(context, reg, ex.Rhs, ec, thenlabel, elselabel, hasnextcond, lb)
		case "or":
			nextcondlabel := context.NewLabel()
			compileLogicalOpExprAux(context, reg, ex.Lhs, ec, thenlabel, nextcondlabel, true, lb)
			context.SetLabelPc(nextcondlabel, context.Code.LastPC())
			compileLogicalOpExprAux(context, reg, ex.Rhs, ec, thenlabel, elselabel, hasnextcond, lb)
		}
		return
	case *ast.RelationalOpExpr:
		if thenlabel == elselabel {
			flip ^= 1
			jumplabel = lb.t
			lb.b = true
		} else if thenlabel == lb.e {
			jumplabel = lb.t
			lb.b = true
		} else if elselabel == lb.e {
			jumplabel = lb.f
			lb.b = true
		}
		compileRelationalOpExprAux(context, reg, ex, flip, jumplabel)
		return
	}

	a := reg
	sreg := savereg(ec, a)
	isLastAnd := elselabel == lb.e && thenlabel != elselabel
	isLastOr := thenlabel == lb.e && hasnextcond

	if ident, ok := expr.(*ast.IdentExpr); ok && (isLastAnd || isLastOr) && getIdentRefType(context, context, ident) == ecLocal {
		b := context.FindLocalVar(ident.Value)
		op := OP_TESTSET
		if sreg == b {
			op = OP_TEST
		}
		code.AddABC(op, sreg, b, 0^flip, sline(expr))
	} else if !hasnextcond && thenlabel == elselabel {
		reg += compileExpr(context, reg, expr, &expcontext{ec.ctype, intMax(a, sreg), ec.varargopt})
		last := context.Code.Last()
		if opGetOpCode(last) == OP_MOVE && opGetArgA(last) == a {
			context.Code.SetA(context.Code.LastPC(), sreg)
		} else {
			context.Code.AddABC(OP_MOVE, sreg, a, 0, sline(expr))
		}
	} else {
		reg += compileExpr(context, reg, expr, ecnone(0))
		if jumplabel == lb.e && sreg != a {
			code.AddABC(OP_TESTSET, sreg, a, 0^flip, sline(expr))
		} else {
			code.AddABC(OP_TEST, a, 0, 0^flip, sline(expr))
		}
	}
	code.AddASbx(OP_JMP, 0, jumplabel, sline(expr))
} // }}}

func compileFuncCallExpr(context *funcContext, reg int, expr *ast.FuncCallExpr, ec *expcontext) int { // {{{
	funcreg := reg
	argc := len(expr.Args)
	islastvararg := false
	name := "(anonymous)"

	if expr.Func != nil { // hoge.func()
		reg += compileExpr(context, reg, expr.Func, ecnone(0))
		name = getExprName(context, expr.Func)
	} else { // hoge:method()
		b := reg
		compileExprWithMVPropagation(context, expr.Receiver, &reg, &b)
		c := loadRk(context, &reg, expr, LString(expr.Method))
		context.Code.AddABC(OP_SELF, funcreg, b, c, sline(expr))
		// increments a register for an implicit "self"
		reg = b + 1
		reg2 := funcreg + 2
		if reg2 > reg {
			reg = reg2
		}
		argc += 1
		name = string(expr.Method)
	}

	for i, ar := range expr.Args {
		islastvararg = (i == len(expr.Args)-1) && isVarArgReturnExpr(ar)
		if islastvararg {
			compileExpr(context, reg, ar, ecnone(-2))
		} else {
			reg += compileExpr(context, reg, ar, ecnone(0))
		}
	}
	b := argc + 1
	if islastvararg {
		b = 0
	}
	context.Code.AddABC(OP_CALL, funcreg, b, ec.varargopt+2, sline(expr))
	context.Proto.DbgCalls = append(context.Proto.DbgCalls, DbgCall{Pc: context.Code.LastPC(), Name: name})

	if ec.varargopt == 0 && shouldmove(ec, funcreg) {
		context.Code.AddABC(OP_MOVE, ec.reg, funcreg, 0, sline(expr))
		return 1
	}
	if context.RegTop() > (funcreg+2+ec.varargopt) || ec.varargopt < -1 {
		return 0
	}
	return ec.varargopt + 1
} // }}}

func loadRk(context *funcContext, reg *int, expr ast.Expr, cnst LValue) int { // {{{
	cindex := context.ConstIndex(cnst)
	if cindex <= opMaxIndexRk {
		return opRkAsk(cindex)
	} else {
		ret := *reg
		*reg++
		context.Code.AddABx(OP_LOADK, ret, cindex, sline(expr))
		return ret
	}
} // }}}

func getIdentRefType(context *funcContext, current *funcContext, expr *ast.IdentExpr) expContextType { // {{{
	if current == nil {
		return ecGlobal
	} else if current.FindLocalVar(expr.Value) > -1 {
		if current == context {
			return ecLocal
		}
		return ecUpvalue
	}
	return getIdentRefType(context, current.Parent, expr)
} // }}}

func getExprName(context *funcContext, expr ast.Expr) string { // {{{
	switch ex := expr.(type) {
	case *ast.IdentExpr:
		return ex.Value
	case *ast.AttrGetExpr:
		switch kex := ex.Key.(type) {
		case *ast.StringExpr:
			return kex.Value
		}
		return "?"
	}
	return "?"
} // }}}

func patchCode(context *funcContext) { // {{{
	if context.Code.overflow {
		raiseCompileError(context, context.Proto.LineDefined, "register overflow(too many local variables)")
	}
	maxreg := 1
	if np := int(context.Proto.NumParameters); np > 1 {
		maxreg = np
	}
	prevMove := false
	hasConsecMove := false
	code := context.Code.List()
	nConsts := len(context.Proto.Constants)
	for pc := 0; pc < len(code); pc++ {
		inst := code[pc]
		curop := opGetOpCode(inst)
		switch curop {
		case OP_CLOSURE:
			pc += int(context.Proto.FunctionPrototypes[opGetArgBx(inst)].NumUpvalues)
			if reg := opGetArgA(inst); reg > maxreg {
				maxreg = reg
			}
			prevMove = false
			continue
		case OP_ADD, OP_SUB, OP_MUL, OP_DIV:
			if reg := opGetArgA(inst); reg > maxreg {
				maxreg = reg
			}
			b := opGetArgB(inst)
			c := opGetArgC(inst)
			if !opIsK(b) {
				if !opIsK(c) {
					switch curop {
					case OP_ADD:
						context.Code.SetOpCode(pc, OP_ADDVV)
					case OP_SUB:
						context.Code.SetOpCode(pc, OP_SUBVV)
					case OP_MUL:
						context.Code.SetOpCode(pc, OP_MULVV)
					case OP_DIV:
						context.Code.SetOpCode(pc, OP_DIVVV)
					}
				} else {
					kc := opIndexK(c)
					if kc < nConsts {
						if _, ok := context.Proto.Constants[kc].(LNumber); ok {
							switch curop {
							case OP_ADD:
								context.Code.SetOpCode(pc, OP_ADDVN)
							case OP_SUB:
								context.Code.SetOpCode(pc, OP_SUBVN)
							case OP_MUL:
								context.Code.SetOpCode(pc, OP_MULVN)
							case OP_DIV:
								context.Code.SetOpCode(pc, OP_DIVVN)
							}
							context.Code.SetC(pc, kc)
						}
					}
				}
			}
		case OP_LT, OP_LE:
			b := opGetArgB(inst)
			c := opGetArgC(inst)
			if !opIsK(b) && opIsK(c) {
				kc := opIndexK(c)
				if kc < nConsts {
					if _, ok := context.Proto.Constants[kc].(LNumber); ok {
						if curop == OP_LT {
							context.Code.SetOpCode(pc, OP_LTVN)
						} else {
							context.Code.SetOpCode(pc, OP_LEVN)
						}
						context.Code.SetC(pc, kc)
					}
				}
			}
		case OP_GETTABLE:
			if reg := opGetArgA(inst); reg > maxreg {
				maxreg = reg
			}
			c := opGetArgC(inst)
			if opIsK(c) {
				kc := opIndexK(c)
				if kc < nConsts {
					if n, ok := context.Proto.Constants[kc].(LNumber); ok && isInteger(n) && n >= 1 && n <= 255 {
						context.Code.SetOpCode(pc, OP_GETTABLEI)
						context.Code.SetC(pc, int(n))
					}
				}
			}
		case OP_SETTABLE:
			if reg := opGetArgA(inst); reg > maxreg {
				maxreg = reg
			}
			b := opGetArgB(inst)
			if opIsK(b) {
				kb := opIndexK(b)
				if kb < nConsts {
					if n, ok := context.Proto.Constants[kb].(LNumber); ok && isInteger(n) && n >= 1 && n <= 255 {
						context.Code.SetOpCode(pc, OP_SETTABLEI)
						context.Code.SetB(pc, int(n))
					}
				}
			}
		case OP_SETGLOBAL, OP_SETUPVAL, OP_EQ, OP_TEST,
			OP_CLOSE, OP_NOP:
			/* nothing to do */
		case OP_CALL:
			a := opGetArgA(inst)
			if a > maxreg {
				maxreg = a
			}
			if reg := a + opGetArgC(inst) - 2; reg > maxreg {
				maxreg = reg
			}
			if reg := a + opGetArgB(inst) - 1; reg > maxreg {
				maxreg = reg
			}
		case OP_TAILCALL:
			a := opGetArgA(inst)
			if a > maxreg {
				maxreg = a
			}
			if reg := a + opGetArgB(inst) - 1; reg > maxreg {
				maxreg = reg
			}
		case OP_RETURN:
			a := opGetArgA(inst)
			if reg := a + opGetArgB(inst) - 2; reg > maxreg {
				maxreg = reg
			}
		case OP_FORPREP, OP_FORLOOP:
			if reg := opGetArgA(inst) + 3; reg > maxreg {
				maxreg = reg
			}
		case OP_TFORLOOP:
			a := opGetArgA(inst)
			c := opGetArgC(inst)
			need := a + 5
			if a+2+c > need {
				need = a + 2 + c
			}
			if need > maxreg {
				maxreg = need
			}
		case OP_SETLIST:
			if reg := opGetArgA(inst) + opGetArgB(inst); reg > maxreg {
				maxreg = reg
			}
			if opGetArgC(inst) == 0 {
				prevMove = false
				pc++
				continue
			}
		case OP_CONCAT:
			if reg := opGetArgA(inst); reg > maxreg {
				maxreg = reg
			}
			if reg := opGetArgC(inst); reg > maxreg {
				maxreg = reg
			}
		case OP_VARARG:
			if reg := opGetArgA(inst) + opGetArgB(inst) - 1; reg > maxreg {
				maxreg = reg
			}
		case OP_SELF:
			if reg := opGetArgA(inst) + 1; reg > maxreg {
				maxreg = reg
			}
		case OP_LOADNIL:
			if reg := opGetArgB(inst); reg > maxreg {
				maxreg = reg
			}
		case OP_NEWRECORD:
			a := opGetArgA(inst)
			bx := opGetArgBx(inst)
			if a > maxreg {
				maxreg = a
			}
			if bx < len(context.Proto.RecordLayouts) && context.Proto.RecordLayouts[bx].Mode == recModeBatch {
				if top := a + len(context.Proto.RecordLayouts[bx].Keys); top > maxreg {
					maxreg = top
				}
			}
		case OP_INITRECORD:
			a := opGetArgA(inst)
			if a > maxreg {
				maxreg = a
			}
			c := opGetArgC(inst)
			if !opIsK(c) && c > maxreg {
				maxreg = c
			}
		case OP_JMP: // jump to jump optimization
			distance := 0
			count := 0 // avoiding infinite loops
			curPc := pc
			for jmp := inst; opGetOpCode(jmp) == OP_JMP && count < 5; {
				var d int
				if curPc < pc {
					// Already patched in an earlier iteration: sBx is a relative offset, not a label ID.
					d = curPc + opGetArgSbx(jmp) - pc
				} else {
					d = context.GetLabelPc(opGetArgSbx(jmp)) - pc
				}
				if d > opMaxArgSbx || d < -opMaxArgSbx {
					if count == 0 {
						raiseCompileError(context, context.Proto.LineDefined, "too long to jump.")
					}
					break
				}
				distance = d
				count++
				nextPc := pc + distance + 1
				if nextPc == pc || nextPc < 0 || nextPc >= len(code) {
					break
				}
				curPc = nextPc
				jmp = context.Code.At(nextPc)
			}
			// Never rewrite the OP_JMP immediately following OP_TFORLOOP into OP_NOP,
			// because OP_TFORLOOP unconditionally decodes code[pc] as an OP_JMP.
			if distance == 0 && (pc == 0 || opGetOpCode(context.Code.At(pc-1)) != OP_TFORLOOP) {
				context.Code.SetOpCode(pc, OP_NOP)
			} else {
				context.Code.SetSbx(pc, distance)
			}
		default:
			if reg := opGetArgA(inst); reg > maxreg {
				maxreg = reg
			}
		}

		if curop == OP_MOVE {
			if prevMove {
				hasConsecMove = true
			}
			prevMove = true
		} else {
			prevMove = false
		}
	}
	if hasConsecMove {
		packMoveNSafe(context.Code, context.Proto)
	}
	maxreg++
	if maxreg > 255 {
		raiseCompileError(context, context.Proto.LineDefined, "register overflow(too many local variables)")
	}
	context.Proto.NumUsedRegisters = uint8(maxreg)
} // }}}

// packMoveNSafe fuses runs of consecutive OP_MOVE instructions into OP_MOVEN
// while ensuring no branch/skip target lands inside a fused run and skipping
// OP_CLOSURE upvalue descriptors and OP_SETLIST C==0 extra count words.
func packMoveNSafe(cs *codeStore, proto *FunctionProto) {
	code := cs.List()
	n := len(code)
	var stackBuf [256]bool
	var isTarget []bool
	if n <= len(stackBuf) {
		isTarget = stackBuf[:n]
	} else {
		isTarget = make([]bool, n)
	}
	for pc := 0; pc < n; pc++ {
		inst := code[pc]
		switch opGetOpCode(inst) {
		case OP_CLOSURE:
			pc += int(proto.FunctionPrototypes[opGetArgBx(inst)].NumUpvalues)
		case OP_SETLIST:
			if opGetArgC(inst) == 0 {
				pc++
			}
		case OP_JMP, OP_FORPREP, OP_FORLOOP:
			if tgt := pc + 1 + opGetArgSbx(inst); tgt >= 0 && tgt < n {
				isTarget[tgt] = true
			}
		case OP_LOADBOOL:
			if opGetArgC(inst) != 0 && pc+2 < n {
				isTarget[pc+2] = true
			}
		case OP_EQ, OP_LT, OP_LE, OP_LTVN, OP_LEVN, OP_TEST, OP_TESTSET, OP_TFORLOOP:
			if pc+2 < n {
				isTarget[pc+2] = true
			}
		}
	}
	runStart := -1
	runLen := 0
	flush := func() {
		if runLen > 1 {
			cs.SetOpCode(runStart, OP_MOVEN)
			cs.SetC(runStart, runLen-1)
		}
		runStart = -1
		runLen = 0
	}
	for pc := 0; pc < n; pc++ {
		inst := code[pc]
		op := opGetOpCode(inst)
		if op == OP_CLOSURE {
			flush()
			pc += int(proto.FunctionPrototypes[opGetArgBx(inst)].NumUpvalues)
			continue
		}
		if op == OP_SETLIST && opGetArgC(inst) == 0 {
			flush()
			pc++
			continue
		}
		if op == OP_MOVE {
			if runLen > 0 && (isTarget[pc] || runLen >= opMaxArgsC+1) {
				flush()
			}
			if runLen == 0 {
				runStart = pc
			}
			runLen++
		} else {
			flush()
		}
	}
	flush()
}

func Compile(chunk []ast.Stmt, name string) (proto *FunctionProto, err error) { // {{{
	defer func() {
		if rcv := recover(); rcv != nil {
			if _, ok := rcv.(*CompileError); ok {
				err = rcv.(error)
			} else {
				panic(rcv)
			}
		}
	}()
	err = nil
	parlist := &ast.ParList{HasVargs: true, Names: []string{}}
	funcexpr := &ast.FunctionExpr{ParList: parlist, Stmts: chunk}
	if len(chunk) > 0 {
		funcexpr.SetLastLine(sline(chunk[0]))
		funcexpr.SetLastLine(eline(chunk[len(chunk)-1]) + 1)
	}
	context := newFuncContext(name, nil)
	compileFunctionExpr(context, funcexpr, ecnone(0))
	proto = context.Proto
	return
} // }}}
