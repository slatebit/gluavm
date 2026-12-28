# gluavm Embedding Guide

This guide covers embedding `gluavm` in Go applications: value handling, Go ↔ Lua calls, zero-allocation unboxed APIs, coroutines, sandboxing, concurrency, and operational invariants.

For the full Go API reference, see [pkg.go.dev/github.com/slatebit/gluavm](https://pkg.go.dev/github.com/slatebit/gluavm).

## Contents

- [Data Model](#data-model)
- [Calling Go from Lua](#calling-go-from-lua)
- [Calling Lua from Go](#calling-lua-from-go)
- [Unboxed Go API Fast Paths](#unboxed-go-api-fast-paths)
- [User-Defined Go Types](#user-defined-go-types)
- [Packaging Go Modules](#packaging-go-modules)
- [Sandboxing and Selective Standard Libraries](#sandboxing-and-selective-standard-libraries)
- [Context Cancellation and Deadlines](#context-cancellation-and-deadlines)
- [Precompiling and Sharing Bytecode](#precompiling-and-sharing-bytecode)
- [Coroutines](#coroutines)
- [Concurrency, Pooling, and Channels](#concurrency-pooling-and-channels)
- [State Sizing and Options](#state-sizing-and-options)
- [Operational Invariants](#operational-invariants)

---

## Data Model

In `gluavm`, the Lua stack is used only to pass arguments and receive return values. Public Go APIs represent Lua values through the `LValue` interface (`String() string` and `Type() LValueType`):

| Go type | Underlying type | `Type()` constant | Predefined values |
|---|---|---|---|
| `LNilType` | constant | `LTNil` | `LNil` |
| `LBool` | constant | `LTBool` | `LTrue`, `LFalse` |
| `LNumber` | `float64` | `LTNumber` | — |
| `LString` | `string` | `LTString` | — |
| `LTable` | struct pointer | `LTTable` | — |
| `LFunction` | struct pointer | `LTFunction` | — |
| `LUserData` | struct pointer | `LTUserData` | — |
| `LState` | struct pointer | `LTThread` | — |
| `LChannel` | `chan LValue` | `LTChannel` | — |

Inspect values using type assertions or `Type()`:

```go
lv := L.Get(-1)
if s, ok := lv.(lua.LString); ok {
    fmt.Println(string(s))
}
if lv.Type() != lua.LTNumber {
    return errors.New("number expected")
}
```

For Lua truthiness (only `nil` and `false` are falsy), use `lua.LVAsBool(lv)` and `lua.LVIsFalse(lv)`:

```go
if lv == lua.LTrue {
    // exact boolean true
}
if lua.LVAsBool(lv) {
    // truthy in Lua (everything except nil and false)
}
```

Direct methods on struct-backed values (`*LTable`, `*LFunction`, `*LUserData`) perform raw operations without invoking metamethods or Lua error handlers.

---

## Calling Go from Lua

Register Go functions matching `type LGFunction func(*LState) int`. Read arguments starting at index `1`, push results, and return the result count:

```go
func clamp(L *lua.LState) int {
    x := L.CheckNumber(1)
    lo := L.CheckNumber(2)
    hi := L.CheckNumber(3)
    if x < lo {
        x = lo
    } else if x > hi {
        x = hi
    }
    L.PushNumber(x)
    return 1
}

func main() {
    L := lua.NewState()
    defer L.Close()

    L.SetGlobal("clamp", L.NewFunction(clamp))
    if err := L.DoString(`assert(clamp(15, 0, 10) == 10)`); err != nil {
        panic(err)
    }
}
```

---

## Calling Lua from Go

Use `CallByParam` with `Protect: true` to catch Lua errors as a Go `error`:

```go
L := lua.NewState()
defer L.Close()

if err := L.DoString(`
    function score(base, bonus)
        return base * 1.5 + bonus
    end
`); err != nil {
    panic(err)
}

if err := L.CallByParam(lua.P{
    Fn:      L.GetGlobal("score"),
    NRet:    1,
    Protect: true,
}, lua.LNumber(100), lua.LNumber(25)); err != nil {
    panic(err)
}
res := L.Get(-1)
L.Pop(1)
fmt.Println(res) // 175
```

Setting `Protect: false` causes Lua runtime errors to panic in Go instead of returning an `error`.

---

## Unboxed Go API Fast Paths

Internally, `gluavm` stores VM registers in 16-byte tagged values rather than boxed `LValue` interfaces. To avoid interface boxing across tight Go ↔ Lua call boundaries, `*LState` provides typed stack methods:

- **Push**: `PushNumber(LNumber)`, `PushString(string)`, `PushBool(bool)`, `PushNil()`
- **Read**: `GetNumber(idx) (LNumber, bool)`, `GetString(idx) (string, bool)`, `GetBool(idx) (bool, bool)`, `GetType(idx) LValueType`

```go
// Zero-allocation Go callback invoked from Lua
L.SetGlobal("lerp", L.NewFunction(func(L *lua.LState) int {
    a, _ := L.GetNumber(1)
    b, _ := L.GetNumber(2)
    t, _ := L.GetNumber(3)
    L.PushNumber(a + (b-a)*t)
    return 1
}))

// Zero-allocation Go -> Lua call loop
fn := L.GetGlobal("step").(*lua.LFunction)
for i := 0; i < 10000; i++ {
    L.Push(fn)
    L.PushNumber(lua.LNumber(i))
    L.PushNumber(0.016)
    L.Call(2, 1)
    out, _ := L.GetNumber(-1)
    L.Pop(1)
    _ = out
}
```

---

## User-Defined Go Types

Expose Go structs to Lua by wrapping pointers inside `*lua.LUserData` with a registered type metatable:

```go
type Vec2 struct {
    X, Y float64
}

const vec2TypeName = "vec2"

func registerVec2(L *lua.LState) {
    mt := L.NewTypeMetatable(vec2TypeName)
    L.SetGlobal("vec2", mt)
    L.SetField(mt, "new", L.NewFunction(func(L *lua.LState) int {
        ud := L.NewUserData()
        ud.Value = &Vec2{X: float64(L.CheckNumber(1)), Y: float64(L.CheckNumber(2))}
        L.SetMetatable(ud, L.GetTypeMetatable(vec2TypeName))
        L.Push(ud)
        return 1
    }))
    L.SetField(mt, "__index", L.SetFuncs(L.NewTable(), map[string]lua.LGFunction{
        "length": func(L *lua.LState) int {
            v := checkVec2(L, 1)
            L.PushNumber(lua.LNumber(math.Hypot(v.X, v.Y)))
            return 1
        },
        "translate": func(L *lua.LState) int {
            v := checkVec2(L, 1)
            v.X += float64(L.CheckNumber(2))
            v.Y += float64(L.CheckNumber(3))
            return 0
        },
    }))
}

func checkVec2(L *lua.LState, idx int) *Vec2 {
    ud := L.CheckUserData(idx)
    if v, ok := ud.Value.(*Vec2); ok {
        return v
    }
    L.ArgError(idx, vec2TypeName+" expected")
    return nil
}
```

---

## Packaging Go Modules

Group related functions into a preloadable module accessible via `require`:

```go
package metrics

import lua "github.com/slatebit/gluavm"

func Loader(L *lua.LState) int {
    mod := L.SetFuncs(L.NewTable(), map[string]lua.LGFunction{
        "inc": func(L *lua.LState) int {
            // record counter increment
            return 0
        },
    })
    L.SetField(mod, "version", lua.LString("1.0"))
    L.Push(mod)
    return 1
}
```

Register and use it in the host state:

```go
L := lua.NewState()
defer L.Close()

L.PreloadModule("metrics", metrics.Loader)
if err := L.DoString(`
    local m = require("metrics")
    m.inc("requests")
`); err != nil {
    panic(err)
}
```

---

## Sandboxing and Selective Standard Libraries

Set `SkipOpenLibs: true` to prevent untrusted scripts from accessing `io`, `os`, `debug`, or `package.loadlib`, then open only the modules you want:

```go
L := lua.NewState(lua.Options{SkipOpenLibs: true})
defer L.Close()

libs := []struct {
    name string
    fn   lua.LGFunction
}{
    {lua.LoadLibName, lua.OpenPackage}, // OpenPackage must come first if using require
    {lua.BaseLibName, lua.OpenBase},
    {lua.TabLibName, lua.OpenTable},
    {lua.StringLibName, lua.OpenString},
    {lua.MathLibName, lua.OpenMath},
}
for _, lib := range libs {
    if err := L.CallByParam(lua.P{
        Fn:      L.NewFunction(lib.fn),
        NRet:    0,
        Protect: true,
    }, lua.LString(lib.name)); err != nil {
        panic(err)
    }
}
```

---

## Context Cancellation and Deadlines

Attach a standard `context.Context` to bound script execution time. Context checks are amortized inside the VM loop so tight numeric loops incur negligible overhead:

```go
L := lua.NewState()
defer L.Close()

ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
defer cancel()
L.SetContext(ctx)

err := L.DoString(`while true do end`)
// err reports context.DeadlineExceeded
```

Child threads created via `L.NewThread()` inherit their parent's context and return a per-thread cancel function:

```go
co, cancelCo := L.NewThread()
defer cancelCo()
```

---

## Precompiling and Sharing Bytecode

Parse and compile a script once into a `*lua.FunctionProto`, then instantiate and execute it concurrently across independent `LState` instances without re-parsing:

```go
func compileFile(path string) (*lua.FunctionProto, error) {
    f, err := os.Open(path)
    if err != nil {
        return nil, err
    }
    defer f.Close()

    chunk, err := parse.Parse(bufio.NewReader(f), path)
    if err != nil {
        return nil, err
    }
    return lua.Compile(chunk, path)
}

func runCompiled(L *lua.LState, proto *lua.FunctionProto) error {
    L.Push(L.NewFunctionFromProto(proto))
    return L.PCall(0, lua.MultRet, nil)
}
```

Compiled prototypes can also be serialized with `encoding/gob`. Always decode into a fresh zero-value `lua.FunctionProto` before passing it to `NewFunctionFromProto`.

---

## Coroutines

Create coroutines from Go with `NewThread` and drive them with `Resume`:

```go
L := lua.NewState()
defer L.Close()

if err := L.DoString(`
    function counter(n)
        for i = 1, n do
            coroutine.yield(i)
        end
        return "done"
    end
`); err != nil {
    panic(err)
}

co, _ := L.NewThread()
fn := L.GetGlobal("counter").(*lua.LFunction)

st, err, vals := L.Resume(co, fn, lua.LNumber(3))
for st == lua.ResumeYield {
    fmt.Println("yielded:", vals[0])
    st, err, vals = L.Resume(co, fn)
}
if st == lua.ResumeError {
    panic(err)
}
fmt.Println("finished:", vals[0]) // done
```

---

## Concurrency, Pooling, and Channels

An `*LState` is **not goroutine-safe**. Run one `*LState` per goroutine and reuse states across requests with a pool:

```go
type statePool struct {
    mu   sync.Mutex
    idle []*lua.LState
}

func (p *statePool) Get() *lua.LState {
    p.mu.Lock()
    if n := len(p.idle); n > 0 {
        L := p.idle[n-1]
        p.idle = p.idle[:n-1]
        p.mu.Unlock()
        return L
    }
    p.mu.Unlock()
    return lua.NewState()
}

func (p *statePool) Put(L *lua.LState) {
    p.mu.Lock()
    p.idle = append(p.idle, L)
    p.mu.Unlock()
}

func (p *statePool) Close() {
    p.mu.Lock()
    defer p.mu.Unlock()
    for _, L := range p.idle {
        L.Close()
    }
    p.idle = nil
}
```

### Go Channels in Lua

Independent states can exchange values through `lua.LChannel` (Lua's `channel` library). Only send goroutine-safe values (numbers, strings, booleans, `nil`, or read-only plain tables without metatables)—never send `LState`, `LFunction`, `LUserData`, or mutable shared tables across channels.

Lua API:
- `channel.make([bufSize])` → `ch`
- `ch:send(value)`
- `ch:receive()` → `ok, value`
- `ch:close()`
- `channel.select(case1, ...)` → `idx, recv, ok` (cases: `{"|<-", ch [, fn]}`, `{"<-|", ch, val [, fn]}`, `{"default" [, fn]}`)

Go helpers: `ToChannel`, `CheckChannel`, `OptChannel`.

---

## State Sizing and Options

Tune memory footprint and execution limits per state with `lua.Options`:

```go
L := lua.NewState(lua.Options{
    RegistrySize:        1024 * 20, // Initial register stack capacity
    RegistryMaxSize:     1024 * 80, // Auto-grow ceiling (0 disables auto-grow)
    RegistryGrowStep:    32,        // Register stack growth increment
    CallStackSize:       120,       // Maximum Lua call depth
    MinimizeStackMemory: true,      // Grow and shrink call-frame stack on demand
    SkipOpenLibs:        false,     // Skip loading standard libraries
    IncludeGoStackTrace: false,     // Attach Go stack trace on panic errors
})
defer L.Close()
```

Package-level defaults (`lua.RegistrySize`, `lua.RegistryGrowStep`, `lua.CallStackSize`) apply when fields are omitted. Child coroutines created via `L.NewThread()` start with compact auto-growing register and call-frame stacks (64 slots and 8 frames initially) capped at the parent's configured limits (`max(RegistrySize, RegistryMaxSize)` and `CallStackSize`), avoiding upfront allocation for lightweight coroutines. If the parent has a `context.Context`, child contexts are canceled when the thread terminates or is closed, or when the caller invokes the returned `CancelFunc`.

---

## Operational Invariants

To keep internal shapes, inline caches, and fast paths sound when accessing structs directly from Go:

- **Compiled prototypes are immutable**: never mutate `FunctionProto.Constants`, `RecordLayouts`, or `RecordInits` after `Compile`; when decoding via `encoding/gob`, always decode into a fresh zero-value `FunctionProto`.
- **Never copy `*LTable` by value**: always pass tables by pointer (`*lua.LTable`), never `copyTbl := *tbl`.
- **Replace functions rather than mutating fields**: to override a built-in function, assign a new `*lua.LFunction` instead of overwriting `fn.GFunction` in place.
- **Unified integer-key table storage**: `RawSetH` and `RawSetInt` share unified integer storage so every numeric integer key resolves to a single slot.
