<a href="docs/assets/gluavm.png"><img align="right" src="docs/assets/gluavm.svg" alt="gluavm logo" width="128" height="128"></a>

# gluavm

[![Go Reference](https://pkg.go.dev/badge/github.com/slatebit/gluavm.svg)](https://pkg.go.dev/github.com/slatebit/gluavm)
[![CI](https://github.com/slatebit/gluavm/actions/workflows/test.yaml/badge.svg)](https://github.com/slatebit/gluavm/actions/workflows/test.yaml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**gluavm** is a high-performance, low-allocation Lua 5.1 (+ Lua 5.2 `goto`) virtual machine and compiler written in pure Go (no cgo, no JIT).

Forked from [yuin/gopher-lua](https://github.com/yuin/gopher-lua), `gluavm` serves as a drop-in replacement for existing `gopher-lua` applications—keeping Go API compatibility and Lua 5.1 semantics while substantially improving execution throughput and eliminating hot-path allocations.

## Table of Contents

- [Highlights](#highlights)
- [Performance](#performance)
- [Installation](#installation)
- [Usage](#usage)
  - [Quick start](#quick-start)
  - [Data model](#data-model)
  - [Calling Go from Lua](#calling-go-from-lua)
  - [Calling Lua from Go](#calling-lua-from-go)
  - [Unboxed Go API fast paths](#unboxed-go-api-fast-paths)
  - [Coroutines](#coroutines)
  - [Opening a subset of built-in modules](#opening-a-subset-of-built-in-modules)
  - [Creating a Go module](#creating-a-go-module)
  - [User-defined types](#user-defined-types)
  - [Context cancellation and timeouts](#context-cancellation-and-timeouts)
  - [Sharing compiled bytecode across LStates](#sharing-compiled-bytecode-across-lstates)
  - [Goroutines and channels](#goroutines-and-channels)
  - [LState pool pattern](#lstate-pool-pattern)
  - [Callstack, registry, and state options](#callstack-registry-and-state-options)
- [Compatibility and Notes](#compatibility-and-notes)
- [Standalone Interpreter](#standalone-interpreter)
- [Development and Testing](#development-and-testing)
- [License and Acknowledgments](#license-and-acknowledgments)

## Highlights

- **Pure Go, zero cgo, zero external runtime dependencies**: compiles everywhere standard Go compiles (including 32-bit targets) and passes `-d=checkptr` and `-race`.
- **16-byte Go-GC-safe tagged value representation**: internal VM registers, upvalues, and table storage avoid `LValue` interface boxing on hot paths while keeping the public `LValue` Go API intact.
- **Single-loop specialized bytecode VM**: cached frame/register locals, specialized arithmetic/comparison/table instructions, devirtualized call-frame stack with upfront entry capacity checks, and amortized `context.Context` cancellation checks.
- **Flat two-part `LTable` with inline caches**: dense array storage, unified open-addressing hash table, negative metamethod bitmask caching, per-`LState` field inline caches, and pointer-free `pairs`/`ipairs` iteration cursor caches.
- **Fast-path built-in dispatch**: streamlined execution paths for high-frequency `base`, `math`, `string`, and `table` functions.
- **Optional unboxed host boundary APIs**: `PushNumber`, `GetNumber`, `PushString`, `GetString`, `PushBool`, `GetBool`, `PushNil`, and `GetType` eliminate interface boxing across tight Go ↔ Lua call loops.
- **Hardened Lua 5.1 correctness and runtime safety**: fixes a number of long-standing upstream `gopher-lua` bugs—including silent data corruption in parallel assignments (`t[i], x = x, t[i]`) and `and` short-circuit assignments, `pcall`/`break` upvalue-lifecycle corruption, and Go host panics in `CallByParam`, traceback formatting, and coroutine lifecycle edge cases—verified by property-based tests and fuzzing (see [docs/upstream-bugs.md](docs/upstream-bugs.md)).

## Performance

Measured back-to-back against upstream `yuin/gopher-lua` (`75f4976`) on Windows amd64 (`13th Gen Intel Core i9-13900HX`, pinned to all 8 P-cores / `GOMAXPROCS=16`, Go 1.23.8, `benchstat` over 6 runs with `-benchtime=300ms`; all 19 core VM benchmarks `p=0.002`):

| Benchmark | `gopher-lua` (`sec/op`) | `gluavm` (`sec/op`) | Speedup | `gopher-lua` → `gluavm` (`B/op`, `allocs/op`) |
|---|---:|---:|---:|---|
| `VM_IPairs` | `68.73µ` | `6.93µ` | **-89.91% (9.91x)** | `23.3Ki, 2030` → **`0 B, 0`** |
| `VM_Pairs` | `291.42µ` | `33.04µ` | **-88.66% (8.82x)** | `24.9Ki, 99` → **`0 B, 0`** |
| `VM_TableCreatePopulate` | `329.13µ` | `82.84µ` | **-74.83% (3.97x)** | `476.4Ki, 8092` → `210.9Ki, 1000` (-55.7% B, -87.6% allocs) |
| `VM_BuiltinCalls` | `345.43µ` | `87.98µ` | **-74.53% (3.93x)** | `67.3Ki, 3144` → **`0 B, 0`** |
| `VM_SmallTableFields` | `445.3µ` | `120.4µ` | **-72.95% (3.70x)** | `76.2Ki, 304` → **`0 B, 0`** |
| `VM_MathCalls` | `260.98µ` | `72.27µ` | **-72.31% (3.61x)** | `91.7Ki, 6179` → **`0 B, 0`** |
| `VM_MetatableAdd` | `307.07µ` | `89.27µ` | **-70.93% (3.44x)** | `403.7Ki, 5552` → `132.8Ki, 1000` (-67.1% B, -82.0% allocs) |
| `VM_StringOps` | `95.57µ` | `28.25µ` | **-70.44% (3.38x)** | `33.2Ki, 1570` → **`0 B, 0`** |
| `VM_NumericForSum` | `174.95µ` | `53.72µ` | **-69.29% (3.26x)** | `232.3Ki, 929` → **`0 B, 0`** |
| `VM_NumericForWithContext` | `195.77µ` | `60.68µ` | **-69.00% (3.23x)** | `232.3Ki, 929` → **`0 B, 0`** |
| `VM_CallDense` | `115.56µ` | `47.35µ` | **-59.03% (2.44x)** | `44.8Ki, 179` → **`0 B, 0`** |
| `VM_MetatableIndex` | `136.15µ` | `56.59µ` | **-58.43% (2.41x)** | `37.1Ki, 148` → **`0 B, 0`** |
| `VM_Fib20` | `1.036m` | `454.9µ` | **-56.10% (2.28x)** | `704 B, 2` → **`0 B, 0`** |
| `VM_NumericArith` | `677.5µ` | `307.4µ` | **-54.63% (2.20x)** | `388.6Ki, 6398` → **`0 B, 0`** |
| `VM_TailCall` | `36.54µ` | `17.04µ` | **-53.37% (2.14x)** | `14.6Ki, 58` → **`0 B, 0`** |
| `VM_ArrayReadWrite` | `49.01µ` | `22.96µ` | **-53.15% (2.13x)** | `29.3Ki, 117` → **`0 B, 0`** |
| `VM_ClosureUpvalue` | `119.23µ` | `60.96µ` | **-48.87% (1.96x)** | `44.9Ki, 179` → **`0 B, 0`** |
| `VM_LuaCallsGo` | `63.42µ` | `35.77µ` | **-43.59% (1.77x)** | `21.5Ki, 1054` → `7.8Ki, 1000` |
| `VM_GoCallsLua` | `51.73n` | `39.71n` | **-23.22% (1.30x)** | `15 B, 1` → `8 B, 0` |
| **Geomean (19 VM benchmarks)** | **`117.3µ`** | **`38.77µ`** | **-66.94% (~3.03x)** | **15/19 at `0 B/op, 0 allocs/op`** |

With the optional unboxed Go APIs (`PushNumber` / `GetNumber`):

| Benchmark | `gopher-lua` (boxed) | `gluavm` (unboxed) | Speedup | Allocations |
|---|---:|---:|---:|---|
| `GoAPI_LuaCallsGoUnboxed` | `63.42µ` (`21.5Ki, 1054`) | `25.49µ` | **2.49x** | **`0 B/op, 0 allocs/op`** |
| `GoAPI_GoCallsLuaUnboxed` | `51.73n` (`15 B, 1`) | `27.43n` | **1.89x** | **`0 B/op, 0 allocs/op`** |

### Third-party Lua benchmarks (vs `gopher-lua` and native C Lua 5.1.5)

Measured on the same 8 P-cores (3-round median, SHA-256 output verified across engines) using standard open-source Lua benchmark scripts from **The Computer Language Benchmarks Game (CLBG)** and **SciMark 2.0**:

| Suite | `Lua 5.1.5` (C) | `gopher-lua` (`75f4976`) | `gluavm` | `gluavm` vs `gopher-lua` | `gluavm` vs `Lua 5.1.5` |
|---|---:|---:|---:|---:|---:|
| **CLBG (11 matching scripts, geomean)**\* | `1.00x` | `0.33x` | **`0.71x`** | **2.12x** | **71%** (`73%` incl. `fannkuch`) |
| `partialsums` (`2000000`) | `0.512s` | `0.931s` | **`0.361s`** | **2.58x** | **1.42x** |
| `fannkuch` (`9`)\* | `0.196s` | *(wrong output)* | **`0.210s`** | *(fixed)* | **94%** |
| `spectral-norm` (`600`) | `0.556s` | `2.359s` | **`0.799s`** | **2.95x** | **70%** |
| `nbody` (`300000`) | `0.521s` | `2.558s` | **`0.871s`** | **2.94x** | **60%** |
| `mandelbrot` (`800`) | `0.378s` | `1.293s` | **`0.468s`** | **2.76x** | **81%** |
| `binary-trees` (`13`) | `0.458s` | `0.815s` | **`0.517s`** | **1.58x** | **88%** |
| **SciMark 2.0 (`-small`, composite MFLOPS)** | `86.27` | `29.65` | **`70.36`** | **2.37x** | **82%** |

\* Upstream `gopher-lua` produces an incorrect result on `fannkuch` due to a parallel-assignment compiler bug (see [docs/upstream-bugs.md](docs/upstream-bugs.md#11-parallel-assignment-silently-corrupts-data)); `gluavm` matches Lua 5.1.5 bit-for-bit on all 12 scripts.

Run the benchmark suite yourself:

```bash
go test -run=^$ -bench='^Benchmark(VM|GoAPI)_' -benchmem -benchtime=300ms -count=6 .
```

## Installation

```bash
go get github.com/slatebit/gluavm
```

Migrating from `github.com/yuin/gopher-lua` only requires updating your import path:

```go
import (
    lua "github.com/slatebit/gluavm"
)
```

## Usage

`gluavm` preserves the object-oriented Go API model of `gopher-lua`: **the Lua stack is only used for passing arguments and receiving return values.** Refer to the [Lua 5.1 Reference Manual](https://www.lua.org/manual/5.1/) and [Go Package Docs](https://pkg.go.dev/github.com/slatebit/gluavm) for the full API reference.

### Quick start

```go
package main

import (
    lua "github.com/slatebit/gluavm"
)

func main() {
    L := lua.NewState()
    defer L.Close()
    if err := L.DoString(`print("hello from gluavm")`); err != nil {
        panic(err)
    }
}
```

Or execute a Lua file directly:

```go
L := lua.NewState()
defer L.Close()
if err := L.DoFile("hello.lua"); err != nil {
    panic(err)
}
```

### Data model

All Lua values exposed through the Go API implement the `LValue` interface:

- `String() string`
- `Type() LValueType`

| Type name | Go type | `Type()` value | Constants |
|---|---|---|---|
| `LNilType` | constant | `LTNil` | `LNil` |
| `LBool` | constant | `LTBool` | `LTrue`, `LFalse` |
| `LNumber` | `float64` | `LTNumber` | - |
| `LString` | `string` | `LTString` | - |
| `LFunction` | struct pointer | `LTFunction` | - |
| `LUserData` | struct pointer | `LTUserData` | - |
| `LState` | struct pointer | `LTThread` | - |
| `LTable` | struct pointer | `LTTable` | - |
| `LChannel` | `chan LValue` | `LTChannel` | - |

Check types with Go type assertions or `Type()`:

```go
lv := L.Get(-1)
if str, ok := lv.(lua.LString); ok {
    fmt.Println(string(str))
}
if lv.Type() != lua.LTString {
    panic("string required")
}
```

To test `LNilType` and `LBool`, compare against the predefined constants (`LNil`, `LTrue`, `LFalse`). To test Lua truthiness (only `nil` and `false` are falsy), use `LVIsFalse` and `LVAsBool`:

```go
lv := L.Get(-1)
if lv == lua.LTrue {
    // exact boolean true
}
if lua.LVIsFalse(lv) {
    // nil or false
}
if lua.LVAsBool(lv) {
    // truthy in Lua
}
```

Direct methods on struct-backed values (`*LTable`, `*LFunction`, `*LUserData`) bypass metatables and Lua error handling.

### Calling Go from Lua

Any Go callback registered in `gluavm` has signature `type LGFunction func(*LState) int`:

```go
func Double(L *lua.LState) int {
    lv := L.ToInt(1)             // get argument
    L.Push(lua.LNumber(lv * 2))  // push result
    return 1                     // number of results
}

func main() {
    L := lua.NewState()
    defer L.Close()
    L.SetGlobal("double", L.NewFunction(Double))
    if err := L.DoString(`print(double(20))`); err != nil {
        panic(err)
    }
}
```

### Calling Lua from Go

```go
L := lua.NewState()
defer L.Close()
if err := L.DoString(`function double(n) return n * 2 end`); err != nil {
    panic(err)
}
if err := L.CallByParam(lua.P{
    Fn:      L.GetGlobal("double"),
    NRet:    1,
    Protect: true,
}, lua.LNumber(10)); err != nil {
    panic(err)
}
ret := L.Get(-1)
L.Pop(1)
fmt.Println(ret) // 20
```

When `Protect` is `false`, `CallByParam` panics on Lua errors instead of returning an `error`.

### Unboxed Go API fast paths

For hot Go ↔ Lua loops where avoiding `LValue` interface boxing matters, `gluavm` provides typed stack methods directly on `*LState`:

- Push: `PushNumber(LNumber)`, `PushString(string)`, `PushBool(bool)`, `PushNil()`
- Read: `GetNumber(idx) (LNumber, bool)`, `GetString(idx) (string, bool)`, `GetBool(idx) (bool, bool)`, `GetType(idx) LValueType`

```go
// Zero-allocation Go callback called from Lua
L.SetGlobal("addFast", L.NewFunction(func(L *lua.LState) int {
    a, _ := L.GetNumber(1)
    b, _ := L.GetNumber(2)
    L.PushNumber(a + b)
    return 1
}))

// Zero-allocation Go -> Lua call
fn := L.GetGlobal("luaAdd").(*lua.LFunction)
L.Push(fn)
L.PushNumber(10)
L.PushNumber(20)
L.Call(2, 1)
sum, _ := L.GetNumber(-1)
L.Pop(1)
_ = sum
```

### Coroutines

```go
co, _ := L.NewThread()
fn := L.GetGlobal("coro").(*lua.LFunction)
for {
    st, err, values := L.Resume(co, fn)
    if st == lua.ResumeError {
        fmt.Println("error:", err)
        break
    }
    for i, lv := range values {
        fmt.Printf("%v : %v\n", i, lv)
    }
    if st == lua.ResumeOK {
        break
    }
}
```

### Opening a subset of built-in modules

Use `SkipOpenLibs: true` to sandbox an `LState` and load only the libraries you want:

```go
L := lua.NewState(lua.Options{SkipOpenLibs: true})
defer L.Close()
for _, pair := range []struct {
    n string
    f lua.LGFunction
}{
    {lua.LoadLibName, lua.OpenPackage}, // Must be first
    {lua.BaseLibName, lua.OpenBase},
    {lua.TabLibName, lua.OpenTable},
} {
    if err := L.CallByParam(lua.P{
        Fn:      L.NewFunction(pair.f),
        NRet:    0,
        Protect: true,
    }, lua.LString(pair.n)); err != nil {
        panic(err)
    }
}
```

### Creating a Go module

```go
package mymodule

import lua "github.com/slatebit/gluavm"

func Loader(L *lua.LState) int {
    mod := L.SetFuncs(L.NewTable(), exports)
    L.SetField(mod, "name", lua.LString("value"))
    L.Push(mod)
    return 1
}

var exports = map[string]lua.LGFunction{
    "myfunc": func(L *lua.LState) int { return 0 },
}
```

Preload the module in your host program:

```go
L := lua.NewState()
defer L.Close()
L.PreloadModule("mymodule", mymodule.Loader)
if err := L.DoString(`local m = require("mymodule"); m.myfunc(); print(m.name)`); err != nil {
    panic(err)
}
```

### User-defined types

Use `*lua.LUserData` with a type metatable to expose Go structs to Lua:

```go
type Person struct {
    Name string
}

const luaPersonTypeName = "person"

func registerPersonType(L *lua.LState) {
    mt := L.NewTypeMetatable(luaPersonTypeName)
    L.SetGlobal("person", mt)
    L.SetField(mt, "new", L.NewFunction(newPerson))
    L.SetField(mt, "__index", L.SetFuncs(L.NewTable(), map[string]lua.LGFunction{
        "name": personGetSetName,
    }))
}

func newPerson(L *lua.LState) int {
    ud := L.NewUserData()
    ud.Value = &Person{Name: L.CheckString(1)}
    L.SetMetatable(ud, L.GetTypeMetatable(luaPersonTypeName))
    L.Push(ud)
    return 1
}

func checkPerson(L *lua.LState) *Person {
    ud := L.CheckUserData(1)
    if v, ok := ud.Value.(*Person); ok {
        return v
    }
    L.ArgError(1, "person expected")
    return nil
}

func personGetSetName(L *lua.LState) int {
    p := checkPerson(L)
    if L.GetTop() == 2 {
        p.Name = L.CheckString(2)
        return 0
    }
    L.PushString(p.Name)
    return 1
}
```

### Context cancellation and timeouts

`gluavm` supports standard `context.Context` cancellation and deadlines with amortized VM checks, keeping loop overhead minimal:

```go
L := lua.NewState()
defer L.Close()

ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
defer cancel()
L.SetContext(ctx)

err := L.DoString(`while true do end`)
// err contains "context deadline exceeded"
```

Contexts propagate to coroutines created with `L.NewThread()`:

```go
co, coCancel := L.NewThread()
defer coCancel()
```

### Sharing compiled bytecode across LStates

Compile a script once into a `*lua.FunctionProto` and execute it concurrently across multiple independent `LState` instances:

```go
func CompileLua(filePath string) (*lua.FunctionProto, error) {
    file, err := os.Open(filePath)
    if err != nil {
        return nil, err
    }
    defer file.Close()
    chunk, err := parse.Parse(bufio.NewReader(file), filePath)
    if err != nil {
        return nil, err
    }
    return lua.Compile(chunk, filePath)
}

func DoCompiledFile(L *lua.LState, proto *lua.FunctionProto) error {
    L.Push(L.NewFunctionFromProto(proto))
    return L.PCall(0, lua.MultRet, nil)
}
```

### Goroutines and channels

An `LState` is **not goroutine-safe**. Use one `LState` per goroutine and communicate via `LChannel` (`channel` in Lua). Do not send non-goroutine-safe Lua objects (`LState`, `LFunction`, `LUserData`, or tables with metatables) across channels.

Lua `channel` API:
- `channel.make([buf])` → `ch`
- `channel:send(data)`
- `channel:receive()` → `ok, data`
- `channel:close()`
- `channel.select(case1, ...)` → `idx, recv, ok` (cases: `{"|<-", ch [, fn]}`, `{"<-|", ch, val [, fn]}`, `{"default" [, fn]}`)

Go helpers: `ToChannel`, `CheckChannel`, `OptChannel`.

### LState pool pattern

To amortize state initialization across concurrent workers, pool `LState` instances:

```go
type lStatePool struct {
    m     sync.Mutex
    saved []*lua.LState
}

func (pl *lStatePool) Get() *lua.LState {
    pl.m.Lock()
    defer pl.m.Unlock()
    n := len(pl.saved)
    if n == 0 {
        return pl.New()
    }
    x := pl.saved[n-1]
    pl.saved = pl.saved[:n-1]
    return x
}

func (pl *lStatePool) New() *lua.LState {
    L := lua.NewState()
    // Preload scripts or modules here.
    return L
}

func (pl *lStatePool) Put(L *lua.LState) {
    pl.m.Lock()
    defer pl.m.Unlock()
    pl.saved = append(pl.saved, L)
}

func (pl *lStatePool) Shutdown() {
    for _, L := range pl.saved {
        L.Close()
    }
}
```

### Callstack, registry, and state options

Configure per-state limits and behavior via `lua.Options`:

```go
L := lua.NewState(lua.Options{
    RegistrySize:        1024 * 20, // Initial register stack size
    RegistryMaxSize:     1024 * 80, // Max auto-grow size (0 disables auto-grow)
    RegistryGrowStep:    32,        // Step size when growing the registry
    CallStackSize:       120,       // Max Lua call depth
    MinimizeStackMemory: true,      // Auto-grow and shrink callstack memory on demand
    SkipOpenLibs:        false,     // Skip opening standard libraries
    IncludeGoStackTrace: false,     // Include Go stack trace in panic errors
})
defer L.Close()
```

Package-level defaults (`lua.RegistrySize`, `lua.RegistryGrowStep`, `lua.CallStackSize`) can also be customized when options are omitted. Child threads created via `L.NewThread()` inherit their parent's sizing configuration.

## Compatibility and Notes

### Differences from standard Lua 5.1

`gluavm` preserves `gopher-lua`'s intentional extensions and standard library scope:

- **Extensions**:
  - `channel` type and `channel.*` API for Go goroutine communication.
  - Lua 5.2 `goto` and `::label::` statements (`goto` is a reserved keyword).
  - `os.setenv(name, value)`.
- **Unsupported Lua 5.1 features**:
  - `string.dump`, `os.setlocale`, `package.loadlib`, `lua_Debug.namewhat`, and debug hooks.
- **Other notes**:
  - `collectgarbage()` ignores arguments and invokes Go's `runtime.GC()`.
  - `file:setvbuf` does not support line buffering; daylight saving time is not supported.

### Notable fixes over upstream `gopher-lua`

In addition to performance improvements, `gluavm` fixes a number of correctness and crash bugs present in upstream `gopher-lua` (`75f4976`), including:

- Parallel-assignment conflict corruption (`t[i], x = x, t[i]`, `o.x, a = a, b`) and `and` short-circuit assignment retaining stale values.
- `pcall`/`xpcall` error recovery prematurely closing active outer upvalues, and `break` out of nested blocks skipping upvalue closure.
- Unrecovered Go host panics on empty-string function names during traceback formatting, `CallByParam(Protect: true)` / `GPCall` argument push overflows, coroutine tail-calling `coroutine.yield`, and resuming `"normal"` ancestor coroutines.
- Coroutine `wrap` error thread-state corruption, dead-coroutine `Resume` call-stack frame leaks, and `table.remove` mishandling trailing `nil`s.

See [docs/upstream-bugs.md](docs/upstream-bugs.md) for minimal reproducers, 3-way comparisons against Lua 5.1.5, and known upstream behaviors currently preserved for compatibility.

### Operational invariants for Go embedders

To keep internal caches and fast paths sound, observe these invariants when interacting with internal structs from Go:

- **Compiled prototypes are read-only**: do not mutate `FunctionProto.Constants` after `Compile`.
- **Pass `*LTable` by pointer**: never shallow-copy an `LTable` struct by value (`b := *tbl`).
- **Replace functions rather than mutating fields**: if overriding a built-in function, assign a new `*LFunction` instead of overwriting `fn.GFunction` in place.
- **Unified table storage**: `RawSetH` and `RawSetInt` share unified integer-key storage so each key maps to a single value.

## Standalone Interpreter

Install the `glua` CLI interpreter:

```bash
go install github.com/slatebit/gluavm/cmd/glua@latest
```

`glua` supports the same command-line flags as the standard `lua` interpreter.

## Development and Testing

`vm.go` and `state.go` are maintained directly as standard Go files (the legacy Python `go-inline` preprocessor has been retired).

```bash
go build ./...
go test -count=1 ./...
go test -race -count=1 ./...
go test -gcflags=all=-d=checkptr -count=1 ./...
```

See [CONTRIBUTING.md](.github/CONTRIBUTING.md) for contribution guidelines.

## License and Acknowledgments

MIT License — see [LICENSE](LICENSE).

`gluavm` is forked from [yuin/gopher-lua](https://github.com/yuin/gopher-lua) (originally created by Yusuke Inuzuka).
