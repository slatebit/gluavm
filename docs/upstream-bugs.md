# Upstream `gopher-lua` Bugs and Semantic Notes

This document catalogs verified bugs and Lua 5.1 semantic discrepancies present in upstream [`yuin/gopher-lua`](https://github.com/yuin/gopher-lua) (baseline commit `75f4976`), separating issues that **`gluavm` has fixed** from historical upstream behaviors that **`gluavm` currently preserves** for compatibility or scope reasons.

Every reproducer below has been verified side-by-side against reference **Lua 5.1.5** (C), upstream **`gopher-lua` (`75f4976`)**, and **`gluavm`**.

---

## 1. Upstream Bugs Fixed in `gluavm`

### 1.1 Parallel assignment silently corrupts data

- **Severity**: High (silent data corruption in ordinary Lua code)
- **Test coverage**: [`TestParallelAssignmentSemantics`](../compiler_regression_test.go)

**Reproducer:**

```lua
local a, b = 1, 2
local o = {}
o.x, a = a, b

local p = {1, 2, 3}
local t = 99
p[2], t = t, p[2]

print(o.x, a, "|", p[2], t)
```

| Engine | Output |
|---|---|
| Lua 5.1.5 | `1   2   \|   99   2` |
| `gopher-lua` (`75f4976`) | `2   2   \|   2   2` |
| `gluavm` | `1   2   \|   99   2` |

**Root cause:** Upstream's compiler commits multi-target assignments right-to-left without copying RHS local variables that conflict with later LHS targets. In `o.x, a = a, b`, `a = b` executes first and overwrites `a` before `o.x = a` reads it. This also causes classic benchmarks such as CLBG `fannkuch` (`p[j], t = t, p[j]`) to produce wrong results on upstream `gopher-lua`.

---

### 1.2 `and` short-circuit assignment retains stale variable value

- **Severity**: High (silent calculation error)
- **Test coverage**: [`TestCompilerAssignmentAndVararg`](../compiler_regression_test.go)

**Reproducer:**

```lua
local t = {}
local x = 42
x = t.missing and 9

local function f() return false end
local y = 42
y = f() and 5

print(x, y)
```

| Engine | Output |
|---|---|
| Lua 5.1.5 | `nil   false` |
| `gopher-lua` (`75f4976`) | `42   42` |
| `gluavm` | `nil   false` |

**Root cause:** When the left operand of `and` is a non-local expression (such as a table lookup or function call), upstream emits `OP_TEST` and branches around the right operand without writing the falsy LHS result back into the destination register.

---

### 1.3 `pcall` / `xpcall` error prematurely closes active outer upvalues

- **Severity**: High (silent closure corruption)
- **Test coverage**: [`TestVMExecutionAndErrorRecovery`](../vm_regression_test.go)

**Reproducer:**

```lua
local x = 1
local function get() return x end

local ok = pcall(function() error("boom") end)
x = 2

print(ok, x, get())
```

| Engine | Output |
|---|---|
| Lua 5.1.5 | `false   2   2` |
| `gopher-lua` (`75f4976`) | `false   2   1` |
| `gluavm` | `false   2   2` |

**Root cause:** Upstream's `raiseError` closes *all* open upvalues on the `LState` unconditionally, disconnecting closures captured by outer frames that survive the `pcall` / `xpcall` boundary. `gluavm` scopes upvalue closure to the unwound stack base.

---

### 1.4 `break` exiting nested blocks skips upvalue closure

- **Severity**: High (silent closure corruption)
- **Test coverage**: [`TestCompilerControlFlowAndLimits`](../compiler_regression_test.go)

**Reproducer:**

```lua
local f
while true do
  do
    local x = 9
    f = function() return x end
    break
  end
end
local x = 8
print(f())
```

| Engine | Output |
|---|---|
| Lua 5.1.5 | `9` |
| `gopher-lua` (`75f4976`) | `8` |
| `gluavm` | `9` |

**Root cause:** Upstream's `compileBreakStmt` only checks whether the loop block itself has captured locals, missing intermediate inner `do ... end` blocks along the exit path. The generated `JMP` skips `OP_CLOSE`, allowing the register to be overwritten by subsequent locals.

---

### 1.5 Empty-string function name causes unrecovered Go panic during traceback

- **Severity**: High (crashes Go host process even under `pcall` / `L.DoString`)
- **Test coverage**: [`TestVMExecutionAndErrorRecovery`](../vm_regression_test.go)

**Reproducer:**

```lua
local t = { [""] = error }
local ok, err = pcall(function() t[""]("oops") end)
print(ok, type(err))
```

| Engine | Result |
|---|---|
| Lua 5.1.5 | `false   string` |
| `gopher-lua` (`75f4976`) | Go `panic: runtime error: index out of range [0] with length 0` (escapes `pcall`) |
| `gluavm` | `false   string` |

**Root cause:** `formattedFrameFuncName` indexes `name[0]` without checking `len(name) > 0`, triggering a secondary panic inside error recovery.

---

### 1.6 `CallByParam(Protect: true)` and `GPCall` can still panic on registry overflow

- **Severity**: High (escapes protected Go API call boundary)
- **Test coverage**: [`TestVMExecutionAndErrorRecovery`](../vm_regression_test.go)

**Reproducer (Go):**

```go
L := lua.NewState(lua.Options{RegistrySize: 128, MinimizeStackMemory: true})
defer L.Close()
fn, _ := L.LoadString("return 1")
L.SetTop(127)
err := L.CallByParam(lua.P{Fn: fn, NRet: 1, Protect: true}, lua.LNumber(1))
```

| Engine | Result |
|---|---|
| `gopher-lua` (`75f4976`) | Unrecovered `panic: registry overflow` |
| `gluavm` | Returns `*ApiError` (`registry overflow`) and restores `GetTop() == 127` |

**Root cause:** Function and arguments are pushed onto the stack before entering `PCall`'s panic-recovery scope.

---

### 1.7 Coroutine tail-calling `coroutine.yield` crashes on next `resume`

- **Severity**: High (nil-pointer dereference crash)
- **Test coverage**: [`TestCoroutineLifecycleAndErrors`](../coroutine_regression_test.go)

**Reproducer:**

```lua
local co = coroutine.create(function()
  return coroutine.yield("x")
end)
local ok1, v1 = coroutine.resume(co)
local ok2, v2 = coroutine.resume(co, 42)
print(ok1, v1, "|", ok2, v2)
```

| Engine | Result |
|---|---|
| Lua 5.1.5 | `true   x   \|   true   42` |
| `gopher-lua` (`75f4976`) | `runtime error: invalid memory address or nil pointer dereference` |
| `gluavm` | `true   x   \|   true   42` |

**Root cause:** Tail call removes the caller's frame and `yield` pops the remaining frame, leaving `currentFrame == nil` when the coroutine is later resumed.

---

### 1.8 Resuming a `normal` (parent/ancestor) coroutine overflows the Go stack

- **Severity**: High (fatal unrecoverable Go runtime stack overflow)
- **Test coverage**: [`TestCoroutineOverflowAndBoundaryGuards`](../coroutine_regression_test.go)

**Reproducer:**

```lua
local outer, inner
outer = coroutine.create(function() return coroutine.resume(inner) end)
inner = coroutine.create(function()
  local ok, msg = coroutine.resume(outer)
  return ok, type(msg)
end)
print(coroutine.resume(outer))
```

| Engine | Result |
|---|---|
| Lua 5.1.5 | `true   true   false   string` |
| `gopher-lua` (`75f4976`) | `runtime: goroutine stack exceeds 1000000000-byte limit` (`fatal error: stack overflow`) |
| `gluavm` | `true   true   false   string` |

**Root cause:** Upstream does not reject resuming an ancestor thread in `"normal"` state before re-entering execution.

---

### 1.9 Coroutine lifecycle and `coroutine.wrap` state bugs

- **Severity**: Medium–High (corrupted thread state, wrong return values, call-stack overflow)
- **Test coverage**: [`TestCoroutineLifecycleAndErrors`](../coroutine_regression_test.go)

Three related upstream bugs are fixed together:

1. **`coroutine.wrap` error does not restore `CurrentThread` / parent status:**
   ```lua
   local co = coroutine.create(function()
     local self = coroutine.running()
     local ok = pcall(coroutine.wrap(function() error("boom") end))
     print(ok, coroutine.running() == self, coroutine.status(self))
   end)
   coroutine.resume(co)
   ```
   - Lua 5.1.5 / `gluavm`: `false   true   running`
   - `gopher-lua` (`75f4976`): `false   false   suspended`

2. **Resuming a `coroutine.wrap` thread via `coroutine.resume` or Go `L.Resume` drops the status boolean:**
   ```lua
   local w = coroutine.wrap(function()
     coroutine.yield(coroutine.running())
     return false, "done"
   end)
   local co = w()
   print(coroutine.resume(co))
   ```
   - Lua 5.1.5 / `gluavm`: `true   false   done`
   - `gopher-lua` (`75f4976`): `false   done` (and Go `L.Resume` misclassifies a normal `false` return as `ResumeError`)

3. **Repeated `L.Resume` on a dead coroutine leaks call frames:**
   - Upstream pushes a call frame before checking `th.Dead`, causing repeated `L.Resume` calls on a dead thread to eventually panic with `lua callstack overflow`.

---

### 1.10 `table.remove` / `table.insert` mishandle trailing `nil` and sparse tables

- **Severity**: Medium (Lua 5.1 table library mismatch)
- **Test coverage**: [`TestTableMaxArrayIndexAndUnifiedStorage`](../table_regression_test.go)

**Reproducer:**

```lua
local a = {1, 2, 3}; a[3] = nil
local b = {1, 2, 3}; b[3] = nil; b[true] = 11
print(table.remove(a), table.remove(b))
```

| Engine | Output |
|---|---|
| Lua 5.1.5 | `2   2` |
| `gopher-lua` (`75f4976`) | `nil   nil` |
| `gluavm` | `2   2` |

**Root cause:** Upstream's `Remove` indexes `len(tb.array)` instead of Lua sequence length `#t` (`tb.Len()`), removing the trailing `nil` slot rather than element `#t`.

---

### 1.11 Compiler limit overflows silently wrap instead of returning compile errors

- **Severity**: Medium (silent infinite loops on generated/large Lua scripts)
- **Test coverage**: [`TestCompilerControlFlowAndLimits`](../compiler_regression_test.go)

- Functions exceeding 255 upvalues or 131,071 jump/label instructions silently truncate/wrap bytecode operands in upstream `gopher-lua` (turning control flow into infinite loops). `gluavm` detects both limits and returns a `*CompileError`.

---

## 2. Known Upstream Issues Currently Preserved

To keep drop-in compatibility with existing `gopher-lua` codebases (or avoid invasive changes for rare edge cases), the following upstream behaviors are currently **not** changed in `gluavm`:

### 2.1 Compiler & runtime edge cases

- **`local x = function() return x end` captures itself**: Upstream parses `local x = function() ... end` with the same early local-binding rule as `local function x() ... end`. In Lua 5.1.5, the inner `x` resolves to the outer `x` (`number`), whereas both `gopher-lua` and `gluavm` resolve to the newly defined `function`.
- **Nested calls in generic `for` initializer**: `for k, v in make()({7}) do ... end` fails with `attempt to call a non-function object` because hidden loop-control locals overlap the inner call's register allocation.
- **Same-scope `goto` closing live upvalues**: Jumping backward/forward within the same block can prematurely close an upvalue that remains in scope.
- **Direct Go function as coroutine entry calling yield**: Creating a coroutine directly around a yielding Go function (e.g. `coroutine.create(coroutine.yield)`) crashes on the second resume. Normal Lua entry functions that call `coroutine.yield` or Go functions calling `L.Yield()` work properly.
- **Closed upvalues retaining dead coroutine registry references**: Closing an upvalue preserves its underlying storage reference in the same way as upstream.
- **Ordinary `coroutine.resume` error traceback**: `debug.traceback(co)` omits the innermost directly-failing Lua frame (matching upstream behavior; `coroutine.wrap` preserves full frames).

### 2.2 Standard library differences from Lua 5.1.5

These differences have existed in `gopher-lua` since its initial releases and may be relied upon by existing callers:

| Expression | Lua 5.1.5 | `gopher-lua` & `gluavm` |
|---|---|---|
| `tonumber("1e3")` | `1000` | `nil` |
| `tonumber(10, 2)` | `2` | `10` |
| `"010" + 0` | `10` | `8` (parsed as octal) |
| `select("#", rawset({}, 1, 1))` | `1` (returns table) | `0` |
| `select("#", string.byte("abc"))` | `1` | `3` (returns all bytes) |
| `table.maxn({[42.5] = 1})` | `42.5` | `0` (ignores non-array/float keys) |
| `table.remove(t, 0)` | returns `nil`, no-op | removes last element |
| `for i = "1", "3" do ... end` | coerces strings to numbers | type error |
| Arithmetic metamethods on callable tables | allows tables with `__call` | requires function |
