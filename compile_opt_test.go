package lua

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slatebit/gluavm/parse"
)

// validateProtoBytecode checks structural invariants across a FunctionProto tree:
// atomic bundles (OP_CLOSURE upvalue descriptors, OP_SETLIST C==0 extra count,
// OP_TFORLOOP + OP_JMP, OP_TAILCALL + OP_RETURN A,0), explicit and implicit
// NumUsedRegisters bounds, constant/RK/RecordLayout/RecordInit/upvalue indices,
// and jump/skip targets (never out of bounds or landing inside descriptors,
// extra words, or fused OP_MOVEN bodies).
func validateProtoBytecode(t *testing.T, proto *FunctionProto) {
	t.Helper()
	code := proto.Code
	n := len(code)
	nRegs := int(proto.NumUsedRegisters)
	nConsts := len(proto.Constants)
	nUpvals := int(proto.NumUpvalues)
	isDataWord := make([]bool, n)
	inMoveNBody := make([]bool, n)

	checkReg := func(pc, r int, label string) {
		if r < 0 || r >= nRegs {
			t.Fatalf("%s pc=%d (%s): reg %d out of NumUsedRegisters=%d", proto.SourceName, pc, label, r, nRegs)
		}
	}
	checkConst := func(pc, k int, label string) {
		if k < 0 || k >= nConsts {
			t.Fatalf("%s pc=%d (%s): const idx %d out of range [0,%d)", proto.SourceName, pc, label, k, nConsts)
		}
	}
	checkRK := func(pc, rk int, label string) {
		if opIsK(rk) {
			checkConst(pc, opIndexK(rk), label+"(K)")
		} else {
			checkReg(pc, rk, label+"(R)")
		}
	}

	for pc := 0; pc < n; pc++ {
		inst := code[pc]
		op := opGetOpCode(inst)
		if op < 0 || op > opCodeMax {
			t.Fatalf("%s pc=%d: invalid opcode %d", proto.SourceName, pc, op)
		}
		a := opGetArgA(inst)
		b := opGetArgB(inst)
		c := opGetArgC(inst)
		bx := opGetArgBx(inst)

		switch op {
		case OP_MOVE:
			checkReg(pc, a, "MOVE.A")
			checkReg(pc, b, "MOVE.B")
		case OP_MOVEN:
			checkReg(pc, a, "MOVEN.A")
			checkReg(pc, b, "MOVEN.B")
			if c < 1 || pc+c >= n {
				t.Fatalf("%s pc=%d: invalid OP_MOVEN count %d (len=%d)", proto.SourceName, pc, c, n)
			}
			for k := 1; k <= c; k++ {
				mi := code[pc+k]
				if opGetOpCode(mi) != OP_MOVE {
					t.Fatalf("%s pc=%d+%d: OP_MOVEN body must be OP_MOVE, got %d", proto.SourceName, pc, k, opGetOpCode(mi))
				}
				checkReg(pc+k, opGetArgA(mi), "MOVEN_BODY.A")
				checkReg(pc+k, opGetArgB(mi), "MOVEN_BODY.B")
				inMoveNBody[pc+k] = true
			}
			pc += c
		case OP_LOADK:
			checkReg(pc, a, "LOADK.A")
			checkConst(pc, bx, "LOADK.Bx")
		case OP_LOADBOOL:
			checkReg(pc, a, "LOADBOOL.A")
		case OP_LOADNIL:
			checkReg(pc, a, "LOADNIL.A")
			checkReg(pc, b, "LOADNIL.B")
		case OP_GETUPVAL:
			checkReg(pc, a, "GETUPVAL.A")
			if b >= nUpvals {
				t.Fatalf("%s pc=%d: GETUPVAL %d out of NumUpvalues=%d", proto.SourceName, pc, b, nUpvals)
			}
		case OP_SETUPVAL:
			checkReg(pc, a, "SETUPVAL.A")
			if b >= nUpvals {
				t.Fatalf("%s pc=%d: SETUPVAL %d out of NumUpvalues=%d", proto.SourceName, pc, b, nUpvals)
			}
		case OP_GETGLOBAL, OP_SETGLOBAL:
			checkReg(pc, a, "GLOBAL.A")
			checkConst(pc, bx, "GLOBAL.Bx")
		case OP_GETGLOBALKS:
			checkReg(pc, a, "GETGLOBALKS.A")
			checkConst(pc, bx, "GETGLOBALKS.Bx")
			if _, ok := proto.Constants[bx].(LString); !ok {
				t.Fatalf("%s pc=%d: GETGLOBALKS global const %d must be LString", proto.SourceName, pc, bx)
			}
			if pc+2 >= n {
				t.Fatalf("%s pc=%d: GETGLOBALKS missing paired GETTABLEKS or successor (len=%d)", proto.SourceName, pc, n)
			}
			next := code[pc+1]
			if opGetOpCode(next) != OP_GETTABLEKS || opGetArgA(next) != a || opGetArgB(next) != a || !opIsK(opGetArgC(next)) {
				t.Fatalf("%s pc=%d: GETGLOBALKS must be followed by matching GETTABLEKS", proto.SourceName, pc)
			}
			ck := opIndexK(opGetArgC(next))
			checkConst(pc+1, ck, "GETGLOBALKS.pairK")
			if _, ok := proto.Constants[ck].(LString); !ok {
				t.Fatalf("%s pc=%d: GETGLOBALKS paired field const %d must be LString", proto.SourceName, pc, ck)
			}
		case OP_GETTABLE, OP_GETTABLEKS:
			checkReg(pc, a, "GETTABLE.A")
			checkReg(pc, b, "GETTABLE.B")
			checkRK(pc, c, "GETTABLE.C")
		case OP_GETTABLEI:
			checkReg(pc, a, "GETTABLEI.A")
			checkReg(pc, b, "GETTABLEI.B")
		case OP_SETTABLE, OP_SETTABLEKS:
			checkReg(pc, a, "SETTABLE.A")
			checkRK(pc, b, "SETTABLE.B")
			checkRK(pc, c, "SETTABLE.C")
		case OP_SETTABLEI:
			checkReg(pc, a, "SETTABLEI.A")
			checkRK(pc, c, "SETTABLEI.C")
		case OP_NEWTABLE:
			checkReg(pc, a, "NEWTABLE.A")
		case OP_SELF:
			checkReg(pc, a, "SELF.A")
			checkReg(pc, a+1, "SELF.A+1")
			checkReg(pc, b, "SELF.B")
			checkRK(pc, c, "SELF.C")
		case OP_ADD, OP_SUB, OP_MUL, OP_DIV, OP_MOD, OP_POW:
			checkReg(pc, a, "ARITH.A")
			checkRK(pc, b, "ARITH.B")
			checkRK(pc, c, "ARITH.C")
		case OP_ADDVV, OP_SUBVV, OP_MULVV, OP_DIVVV:
			checkReg(pc, a, "ARITHVV.A")
			checkReg(pc, b, "ARITHVV.B")
			checkReg(pc, c, "ARITHVV.C")
		case OP_ADDVN, OP_SUBVN, OP_MULVN, OP_DIVVN:
			checkReg(pc, a, "ARITHVN.A")
			checkReg(pc, b, "ARITHVN.B")
			checkConst(pc, c, "ARITHVN.C")
		case OP_UNM, OP_NOT, OP_LEN:
			checkReg(pc, a, "UNARY.A")
			checkReg(pc, b, "UNARY.B")
		case OP_CONCAT:
			checkReg(pc, a, "CONCAT.A")
			checkReg(pc, b, "CONCAT.B")
			checkReg(pc, c, "CONCAT.C")
		case OP_EQ, OP_LT, OP_LE:
			checkRK(pc, b, "CMP.B")
			checkRK(pc, c, "CMP.C")
		case OP_LTVN, OP_LEVN:
			checkReg(pc, b, "CMPVN.B")
			checkConst(pc, c, "CMPVN.C")
		case OP_TEST:
			checkReg(pc, a, "TEST.A")
		case OP_TESTSET:
			checkReg(pc, a, "TESTSET.A")
			checkReg(pc, b, "TESTSET.B")
		case OP_CALL:
			checkReg(pc, a, "CALL.A")
			if b > 1 {
				checkReg(pc, a+b-1, "CALL.argTop")
			}
			if c > 1 {
				checkReg(pc, a+c-2, "CALL.retTop")
			}
		case OP_TAILCALL:
			checkReg(pc, a, "TAILCALL.A")
			if b > 1 {
				checkReg(pc, a+b-1, "TAILCALL.argTop")
			}
			if pc+1 >= n || opGetOpCode(code[pc+1]) != OP_RETURN || opGetArgA(code[pc+1]) != a || opGetArgB(code[pc+1]) != 0 {
				t.Fatalf("%s pc=%d: TAILCALL must be immediately followed by RETURN A,0", proto.SourceName, pc)
			}
		case OP_RETURN:
			if b > 1 {
				checkReg(pc, a, "RETURN.A")
				checkReg(pc, a+b-2, "RETURN.top")
			}
		case OP_FORPREP, OP_FORLOOP:
			checkReg(pc, a, "FOR.A")
			checkReg(pc, a+3, "FOR.A+3")
		case OP_TFORLOOP:
			need := a + 5
			if a+2+c > need {
				need = a + 2 + c
			}
			checkReg(pc, a, "TFORLOOP.A")
			checkReg(pc, need, "TFORLOOP.top")
			if pc+1 >= n || opGetOpCode(code[pc+1]) != OP_JMP {
				t.Fatalf("%s pc=%d: TFORLOOP must be immediately followed by OP_JMP", proto.SourceName, pc)
			}
		case OP_SETLIST:
			checkReg(pc, a, "SETLIST.A")
			if b > 0 {
				checkReg(pc, a+b, "SETLIST.top")
			}
			if c == 0 {
				if pc+1 >= n {
					t.Fatalf("%s pc=%d: SETLIST C==0 missing extra batch word", proto.SourceName, pc)
				}
				isDataWord[pc+1] = true
				pc++
			}
		case OP_CLOSURE:
			checkReg(pc, a, "CLOSURE.A")
			if bx < 0 || bx >= len(proto.FunctionPrototypes) {
				t.Fatalf("%s pc=%d: CLOSURE proto idx %d out of range", proto.SourceName, pc, bx)
			}
			nuv := int(proto.FunctionPrototypes[bx].NumUpvalues)
			if pc+nuv >= n {
				t.Fatalf("%s pc=%d: CLOSURE truncated upvalue descriptors (%d)", proto.SourceName, pc, nuv)
			}
			for k := 1; k <= nuv; k++ {
				isDataWord[pc+k] = true
				di := code[pc+k]
				dop := opGetOpCode(di)
				switch dop {
				case OP_MOVE:
					checkReg(pc+k, opGetArgB(di), "CLOSURE_DESC.MOVE")
				case OP_GETUPVAL:
					if opGetArgB(di) >= nUpvals {
						t.Fatalf("%s pc=%d+%d: CLOSURE_DESC upval %d out of NumUpvalues=%d", proto.SourceName, pc, k, opGetArgB(di), nUpvals)
					}
				default:
					t.Fatalf("%s pc=%d+%d: unexpected CLOSURE descriptor op %d", proto.SourceName, pc, k, dop)
				}
			}
			pc += nuv
		case OP_VARARG:
			if b > 1 {
				checkReg(pc, a, "VARARG.A")
				checkReg(pc, a+b-1, "VARARG.top")
			}
		case OP_NEWRECORD:
			checkReg(pc, a, "NEWRECORD.A")
			if bx < 0 || bx >= len(proto.RecordLayouts) {
				t.Fatalf("%s pc=%d: NEWRECORD layout %d out of range", proto.SourceName, pc, bx)
			}
			if proto.RecordLayouts[bx].Mode == recModeBatch {
				checkReg(pc, a+len(proto.RecordLayouts[bx].Keys), "NEWRECORD.batchTop")
			}
		case OP_INITRECORD:
			checkReg(pc, a, "INITRECORD.A")
			if b < 0 || b >= len(proto.RecordInits) {
				t.Fatalf("%s pc=%d: INITRECORD init %d out of range", proto.SourceName, pc, b)
			}
			checkRK(pc, c, "INITRECORD.C")
		case OP_CLOSE, OP_JMP, OP_NOP:
		}
	}

	checkTarget := func(from, tgt int, kind string) {
		if tgt < 0 || tgt >= n {
			t.Fatalf("%s pc=%d (%s): target %d out of range [0,%d)", proto.SourceName, from, kind, tgt, n)
		}
		if isDataWord[tgt] {
			t.Fatalf("%s pc=%d (%s): target %d lands inside descriptor/extra word", proto.SourceName, from, kind, tgt)
		}
		if inMoveNBody[tgt] {
			t.Fatalf("%s pc=%d (%s): target %d lands inside fused OP_MOVEN body", proto.SourceName, from, kind, tgt)
		}
	}

	for pc := 0; pc < n; pc++ {
		if isDataWord[pc] {
			continue
		}
		inst := code[pc]
		switch opGetOpCode(inst) {
		case OP_JMP, OP_FORPREP, OP_FORLOOP:
			checkTarget(pc, pc+1+opGetArgSbx(inst), opProps[opGetOpCode(inst)].Name)
		case OP_LOADBOOL:
			if opGetArgC(inst) != 0 {
				checkTarget(pc, pc+2, "LOADBOOL")
			}
		case OP_EQ, OP_LT, OP_LE, OP_LTVN, OP_LEVN, OP_TEST, OP_TESTSET, OP_TFORLOOP, OP_GETGLOBALKS:
			checkTarget(pc, pc+1, opProps[opGetOpCode(inst)].Name+"(next)")
			checkTarget(pc, pc+2, opProps[opGetOpCode(inst)].Name+"(skip)")
		}
	}

	for _, child := range proto.FunctionPrototypes {
		validateProtoBytecode(t, child)
	}
}

func TestCompilerGenericForRKAndDebugSafety(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Generic for `ipairs(self.children)` encodes RK constant on GETTABLEKS
	// and hits Shape IC at the exact instruction PC without losing debug.getlocal observability.
	fn, err := L.LoadString(`
		local node = { children = { 10, 20, 30 } }
		local function sum(self)
			local s = 0
			for _, v in ipairs(self.children) do
				s = s + v
			end
			return s
		end
		local total = 0
		for i = 1, 10 do
			total = total + sum(node)
		end
		return total, sum, node
	`)
	if err != nil {
		t.Fatal(err)
	}
	validateProtoBytecode(t, fn.Proto)

	L.Push(fn)
	if err := L.PCall(0, 3, nil); err != nil {
		t.Fatal(err)
	}
	nodeTbl := L.Get(-1).(*LTable)
	sumFn := L.Get(-2).(*LFunction)
	total := L.Get(-3).(LNumber)
	L.Pop(3)
	if total != 600 {
		t.Fatalf("total = %v, want 600", total)
	}
	getksPC := -1
	for pc, inst := range sumFn.Proto.Code {
		if opGetOpCode(inst) == OP_GETTABLEKS && opIsK(opGetArgC(inst)) {
			kidx := opIndexK(opGetArgC(inst))
			if sumFn.Proto.stringConstants[kidx] == "children" {
				getksPC = pc
				break
			}
		}
	}
	if getksPC < 0 {
		t.Fatalf("expected OP_GETTABLEKS for 'children' in generic for to use RK constant:\n%s", sumFn.Proto.String())
	}
	if nodeTbl.record == nil {
		t.Fatalf("expected node to be Shape-backed")
	}
	wantSlot, ok := nodeTbl.record.shape.lookup("children", hashString("children"))
	if !ok {
		t.Fatalf("expected 'children' in node shape")
	}
	// mainLoop increments pc before switch, so IC records pc = getksPC + 1.
	icPC := uint32(getksPC + 1)
	icIdx := ((sumFn.Proto.icID << 4) ^ sumFn.Proto.icID ^ uint64(icPC)) & fieldICMask
	ic := &L.ic.entries[icIdx]
	if ic.protoID != sumFn.Proto.icID || ic.pc != icPC ||
		(ic.data&icModeMask) != icModeShape || ic.a != nodeTbl.record.shapeID ||
		(ic.data&icSlotMask) != uint32(wantSlot) {
		t.Fatalf("unexpected Shape IC at exact GETTABLEKS PC=%d (icIdx=%d): got %+v, want proto=%d pc=%d sid=%d slot=%d",
			icPC, icIdx, *ic, sumFn.Proto.icID, icPC, nodeTbl.record.shapeID, wantSlot)
	}

	// 2. Debug observability: `__index` reading `(for state)` and `(for control)` must still see original values.
	if err := L.DoString(`
		local seenState, seenControl, seenKey
		local function f(self)
			for _, c in ipairs(self.children) do
			end
		end
		local obj = setmetatable({}, {
			__index = function(t, k)
				local n1, v1 = debug.getlocal(2, 3)
				local n2, v2 = debug.getlocal(2, 4)
				seenState = (n1 == "(for state)" and v1 == t)
				seenControl = (n2 == "(for control)" and v2 == "children")
				seenKey = k
				return {}
			end
		})
		f(obj)
		assert(seenState, "lost (for state) slot observability")
		assert(seenControl, "lost (for control) slot observability")
		assert(seenKey == "children", "unexpected key")
	`); err != nil {
		t.Fatal(err)
	}

	// 3. Object snapshot preservation in generic for: `for i in t[key()]` where `key()` reassigns `t`.
	if err := L.DoString(`
		local old = { it = function() return 7 end }
		local new = { it = function() return 9 end }
		local t = old
		local function key()
			t = new
			return "it"
		end
		local got
		for i in t[key()] do
			got = i
			break
		end
		assert(got == 7, "object snapshot broken: got " .. tostring(got))
	`); err != nil {
		t.Fatal(err)
	}

	// 4. High constant index (>255) in generic for must stay in register (no RK truncation).
	var sb strings.Builder
	sb.WriteString("local function hi(self)\nlocal _\n")
	for i := 0; i < 265; i++ {
		fmt.Fprintf(&sb, "_ = 'pad_%d'\n", i)
	}
	sb.WriteString(`
		local s = 0
		for _, v in ipairs(self.lateChildren) do
			s = s + v
		end
		return s
	end
	return hi({ lateChildren = { 3, 4, 5 } })
	`)
	fnHi, err := L.LoadString(sb.String())
	if err != nil {
		t.Fatal(err)
	}
	validateProtoBytecode(t, fnHi.Proto)
	L.Push(fnHi)
	if err := L.PCall(0, 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := L.Get(-1); got != LNumber(12) {
		t.Fatalf("high-const generic for = %v, want 12", got)
	}
	L.Pop(1)
}

func TestCompilerASTImmutabilityAndConcurrentCompile(t *testing.T) {
	src := `
		local function f(a)
			local s = 0
			for i = 1, 10 do
				s = s + i
			end
			local x = -(1 + 2)
			local y = -(-a)
			local z = -(a + (3 * 4))
			return s + x + y + z
		end
		return f(5)
	`
	chunk, err := parse.Parse(strings.NewReader(src), "immut.lua")
	if err != nil {
		t.Fatal(err)
	}
	before := parse.Dump(chunk)

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < 10; r++ {
				proto, err := Compile(chunk, "immut.lua")
				if err != nil {
					errCh <- err
					return
				}
				L := NewState()
				L.Push(L.NewFunctionFromProto(proto))
				if err := L.PCall(0, 1, nil); err != nil {
					L.Close()
					errCh <- err
					return
				}
				got := L.Get(-1)
				L.Close()
				// s=55, x=-3, y=5, z=-17 => 40
				if got != LNumber(40) {
					errCh <- fmt.Errorf("got %v, want 40", got)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	after := parse.Dump(chunk)
	if before != after {
		t.Fatalf("Compile mutated caller AST!\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestCompilerMoveNJumpTargetSafetyAndBoundaries(t *testing.T) {
	L := NewState()
	defer L.Close()

	// 1. Consecutive OP_MOVE with goto label landing in the middle:
	// must NOT fuse across the jump target, and MUST fuse the post-label run.
	src := `
		local function test(skipFirst, x, y, z)
			local a, b, c = 0, 0, 0
			if skipFirst then goto mid end
			a = x
			::mid::
			b = y
			c = z
			return a, b, c
		end
		local a1, b1, c1 = test(false, 1, 2, 3)
		local a2, b2, c2 = test(true, 1, 2, 3)
		assert(a1 == 1 and b1 == 2 and c1 == 3)
		assert(a2 == 0 and b2 == 2 and c2 == 3)
		return test
	`
	fn, err := L.LoadString(src)
	if err != nil {
		t.Fatal(err)
	}
	validateProtoBytecode(t, fn.Proto)
	// Positively verify that the post-label b=y; c=z run was fused into OP_MOVEN.
	testProto := fn.Proto.FunctionPrototypes[0]
	movenCount := 0
	for _, inst := range testProto.Code {
		if opGetOpCode(inst) == OP_MOVEN {
			movenCount++
		}
	}
	if movenCount == 0 {
		t.Fatalf("expected post-label consecutive moves to fuse into OP_MOVEN:\n%s", testProto.String())
	}
	L.Push(fn)
	if err := L.PCall(0, 1, nil); err != nil {
		t.Fatal(err)
	}
	L.Pop(1)

	// 2. Positive fusion boundary test across 511, 512, and 513 consecutive OP_MOVEs.
	for _, totalMoves := range []int{511, 512, 513} {
		var sb strings.Builder
		sb.WriteString("local a, b = 1, 2\n")
		for i := 0; i < totalMoves; i++ {
			if i%2 == 0 {
				sb.WriteString("a = b\n")
			} else {
				sb.WriteString("b = a\n")
			}
		}
		sb.WriteString("return a + b\n")
		fnLong, err := L.LoadString(sb.String())
		if err != nil {
			t.Fatalf("moves=%d compile err: %v", totalMoves, err)
		}
		validateProtoBytecode(t, fnLong.Proto)
		movenFound := 0
		for _, inst := range fnLong.Proto.Code {
			if opGetOpCode(inst) == OP_MOVEN {
				movenFound++
				if c := opGetArgC(inst); c > opMaxArgsC {
					t.Fatalf("moves=%d: OP_MOVEN C=%d > opMaxArgsC", totalMoves, c)
				}
			}
		}
		if movenFound == 0 {
			t.Fatalf("moves=%d: expected OP_MOVEN fusion", totalMoves)
		}
		L.Push(fnLong)
		if err := L.PCall(0, 1, nil); err != nil {
			t.Fatalf("moves=%d run err: %v", totalMoves, err)
		}
		if got := L.Get(-1); got != LNumber(4) {
			t.Fatalf("moves=%d got %v, want 4", totalMoves, got)
		}
		L.Pop(1)
	}
}

func TestCallReturnMultiRetFastPathsAndEdgeCases(t *testing.T) {
	// Test both fixed and auto-growing call stacks.
	for _, minStack := range []bool{false, true} {
		t.Run(fmt.Sprintf("MinimizeStack=%v", minStack), func(t *testing.T) {
			L := NewState(Options{
				CallStackSize:       64,
				MinimizeStackMemory: minStack,
			})
			defer L.Close()

			// Register Go function for Lua -> Go tailcall Idx/baseSp verification.
			L.SetGlobal("goThree", L.NewFunction(func(L *LState) int {
				L.PushNumber(3)
				return 1
			}))

			if err := L.DoString(`
				local function ret2(a, b) return a + 1, b + 2 end
				local function ret3(a, b, c) return a + 1, b + 2, c + 3 end
				local function ret1(a) return a * 10 end
				local function ret4(a) return a, a + 1, a + 2, a + 3 end
				local function ret0() end
				local function sum3(p, q, r) return p + q + r end

				-- Exact-match fixed 2 and 3 returns
				local x, y = 0, 0
				for i = 1, 50 do
					x, y = ret2(x, y)
				end
				assert(x == 50 and y == 100)

				local a, b, c = 1, 2, 3
				for i = 1, 20 do
					a, b, c = ret3(a, b, c)
				end
				assert(a == 21 and b == 42 and c == 63)

				-- Mismatched return counts (underflow fills nil, overflow truncates)
				local u1, u2, u3 = ret1(5)
				assert(u1 == 50 and u2 == nil and u3 == nil)
				local v1, v2 = ret4(7)
				assert(v1 == 7 and v2 == 8)
				local z1, z2 = ret0()
				assert(z1 == nil and z2 == nil)

				-- Dynamic top prefixes (return 1, g(); f(1, g()); {1, 2, g()})
				local function dynPrefix() return 10, ret2(1, 2) end
				local d1, d2, d3 = dynPrefix()
				assert(d1 == 10 and d2 == 2 and d3 == 4)
				assert(sum3(10, ret2(1, 2)) == 16)
				local tbl = { 100, ret2(3, 4) }
				assert(tbl[1] == 100 and tbl[2] == 4 and tbl[3] == 6)

				-- Tailcall returning multi-values
				local function tail3(p, q, r) return ret3(p, q, r) end
				local t1, t2, t3 = tail3(10, 20, 30)
				assert(t1 == 11 and t2 == 22 and t3 == 33)

				-- Multi-level Lua call followed by Go tailcall (verifies cf.Idx & baseSp)
				local function outer()
					local function inner()
						return goThree()
					end
					local r = inner()
					return r + 10
				end
				assert(outer() == 13)

				-- Coroutine tail-calling yield
				local co = coroutine.create(function()
					return coroutine.yield("s")
				end)
				local ok1, yv = coroutine.resume(co)
				local ok2, r1, r2 = coroutine.resume(co, 12, 13)
				assert(ok1 and yv == "s" and ok2 and r1 == 12 and r2 == 13)

				-- Coroutine resuming into a fixed 2-return Lua function (hits exact-match multi-return path)
				local function yieldThenRet2()
					local pa, pb = coroutine.yield("pause")
					return pa + 1, pb + 2
				end
				local co2 = coroutine.create(function()
					local rx, ry = yieldThenRet2()
					return rx * 10, ry * 10
				end)
				local c2ok1, c2y = coroutine.resume(co2)
				local c2ok2, c2x, c2z = coroutine.resume(co2, 5, 8)
				assert(c2ok1 and c2y == "pause" and c2ok2 and c2x == 60 and c2z == 100)

				-- Implicit upvalue closure on multi-return exit
				local function makeCap()
					local cap = 1
					local function getter() return cap end
					cap = 42
					return getter, 99
				end
				local gf, tag = makeCap()
				assert(gf() == 42 and tag == 99)

				-- Call stack overflow still raises clean error
				local function inf(n) return 1 + inf(n + 1) end
				local okOv, errOv = pcall(inf, 0)
				assert(not okOv and tostring(errOv):find("stack overflow", 1, true))
			`); err != nil {
				t.Fatal(err)
			}

			// Go caller receiving fixed 2 return values.
			if err := L.DoString(`function goPair(a, b) return a + 10, b + 20 end`); err != nil {
				t.Fatal(err)
			}
			if err := L.CallByParam(P{Fn: L.GetGlobal("goPair"), NRet: 2, Protect: true}, LNumber(1), LNumber(2)); err != nil {
				t.Fatal(err)
			}
			r2 := L.Get(-1)
			r1 := L.Get(-2)
			L.Pop(2)
			if r1 != LNumber(11) || r2 != LNumber(22) {
				t.Fatalf("Go caller multi-return = (%v, %v), want (11, 22)", r1, r2)
			}
		})
	}

	// Direct white-box GC & tail-slot verification: invoke a multi-return Lua function
	// directly from Go (no subsequent Lua instructions to mask uncleared slots), then
	// immediately inspect reg.top, every tail slot, and the popped callFrame before GC.
	L := NewState()
	defer L.Close()
	var freed atomic.Int32
	L.SetGlobal("mkObj", L.NewFunction(func(L *LState) int {
		p := new([64]byte)
		runtime.SetFinalizer(p, func(*[64]byte) { freed.Add(1) })
		ud := L.NewUserData()
		ud.Value = p
		L.Push(ud)
		return 1
	}))
	if err := L.DoString(`
		function pairWithTemps()
			local t1, t2, t3, t4 = mkObj(), mkObj(), mkObj(), mkObj()
			local t5, t6, t7, t8 = mkObj(), mkObj(), mkObj(), mkObj()
			assert(t1 ~= t8 and t2 ~= t7 and t3 ~= t6 and t4 ~= t5)
			return 11, 22
		end
	`); err != nil {
		t.Fatal(err)
	}
	fn := L.GetGlobal("pairWithTemps").(*LFunction)
	L.Push(fn)
	if err := L.PCall(0, 2, nil); err != nil {
		t.Fatal(err)
	}
	if L.reg.top != 2 {
		t.Fatalf("reg.top after PCall(0, 2) = %d, want 2", L.reg.top)
	}
	if L.Get(1) != LNumber(11) || L.Get(2) != LNumber(22) {
		t.Fatalf("got (%v, %v), want (11, 22)", L.Get(1), L.Get(2))
	}
	for i := 2; i < len(L.reg.array); i++ {
		slot := L.reg.array[i]
		if !slot.isNil() || slot.ptr != nil {
			t.Fatalf("tail slot reg[%d] not cleared after fixed multi-return: %+v", i, slot)
		}
	}
	if popped := &L.stack.array[0]; popped.Fn != nil || popped.Parent != nil {
		t.Fatalf("popped callFrame[0] retained pointers: Fn=%v Parent=%v", popped.Fn, popped.Parent)
	}
	L.Pop(2)
	for i := 0; i < 20 && freed.Load() < 8; i++ {
		runtime.GC()
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
	if freed.Load() < 8 {
		t.Fatalf("multi-return callee temp slots pinned objects: freed=%d/8", freed.Load())
	}
}
