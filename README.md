# gluavm

<a href="docs/assets/gluavm.png"><img align="right" src="docs/assets/gluavm.svg" alt="gluavm logo" width="96" height="96"></a>
[![Go Reference](https://pkg.go.dev/badge/github.com/slatebit/gluavm.svg)](https://pkg.go.dev/github.com/slatebit/gluavm)
[![CI](https://github.com/slatebit/gluavm/actions/workflows/test.yaml/badge.svg)](https://github.com/slatebit/gluavm/actions/workflows/test.yaml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**gluavm** is a high-performance, low-allocation Lua 5.1 (+ Lua 5.2 `goto`) virtual machine and compiler written in pure Go—with **zero cgo**, **zero JIT**, and **zero external dependencies**.

Designed as a drop-in replacement for [`yuin/gopher-lua`](https://github.com/yuin/gopher-lua), `gluavm` replaces the core execution engine, value representation, table layout, and inline caching architecture to reach **77%–84% of native C Lua 5.1.5 speed** (and **2.3x–3.1x faster than `gopher-lua`**) while keeping Go API compatibility and eliminating hot-path allocations.

## Why gluavm?

| Area | Upstream `gopher-lua` | `gluavm` |
|---|---|---|
| **Value representation** | Boxed `LValue` interface on every register, upvalue, and table slot | **16-byte Go-GC-safe tagged value** (`tvalue`) internally; zero interface boxing on hot paths |
| **Table storage** | Dual Go `map`s (`dict` + `strdict`) + array slice | **112-byte Shape-backed `LTable`**: dense array + compile-time & dynamic hidden classes (shapes) + unified open-addressing hash fallback |
| **Field & OOP dispatch** | Map lookup + metatable chain walk on every access | **32-byte pointer-free 4-mode inline cache**: Dictionary, 2-way Shape (with missing-slot cache), dynamic Shape transitions, and 2-way self-index prototype method IC |
| **VM dispatch & calls** | Closure-based dispatch, interface-boxed frames, per-step checks | Single-loop specialized bytecode VM, devirtualized call-frame stack, upfront frame capacity checks, amortized `context.Context` checks |
| **Iteration & built-ins** | Allocates closure/iterators and boxes numbers on `pairs`/`ipairs`/`math`/`string` | **Zero-allocation** pointer-free `pairs`/`ipairs` cursor caches and fast-path built-in dispatch |
| **Go ↔ Lua boundary** | Boxed `LValue` only | Compatible `LValue` API + optional **zero-allocation unboxed APIs** (`PushNumber`/`GetNumber`, `PushString`/`GetString`, `PushBool`/`GetBool`) |
| **Lua 5.1 correctness** | Multiple silent data-corruption & host-panic bugs | Fixes parallel-assignment corruption, `and` short-circuit bugs, upvalue-lifecycle corruption, and Go host panics ([details](docs/upstream-bugs.md)) |

All optimizations stay 100% standard pure Go: compiles on 64-bit and 32-bit targets and passes `go test -race` and `-gcflags=all=-d=checkptr=2`.

## Performance

### Core VM Benchmarks (vs `yuin/gopher-lua`)

Measured back-to-back against upstream `yuin/gopher-lua` (`75f4976`) on Windows amd64 (`13th Gen Intel Core i9-13900HX`, pinned to all 8 P-cores / `GOMAXPROCS=16`, Go 1.23.8, `benchstat` over 6 interleaved runs with `-benchtime=300ms`; all 19 core VM benchmarks `p=0.002`):

| Benchmark | `gopher-lua` (`sec/op`) | `gluavm` (`sec/op`) | Speedup | `gopher-lua` → `gluavm` (`B/op`, `allocs/op`) |
|---|---:|---:|---:|---|
| `VM_IPairs` | `71.17µ` | `7.39µ` | **-89.62% (9.63x)** | `23.3Ki, 2030` → **`0 B, 0`** |
| `VM_Pairs` | `302.50µ` | `34.07µ` | **-88.74% (8.88x)** | `24.9Ki, 99` → **`0 B, 0`** |
| `VM_TableCreatePopulate` | `339.08µ` | `59.90µ` | **-82.33% (5.66x)** | `476.4Ki, 8092` → `109.4Ki, 1000` (-77.0% B, -87.6% allocs) |
| `VM_MetatableAdd` | `310.59µ` | `83.45µ` | **-73.13% (3.72x)** | `403.7Ki, 5552` → `109.4Ki, 1000` (-72.9% B, -82.0% allocs) |
| `VM_BuiltinCalls` | `358.77µ` | `97.60µ` | **-72.80% (3.68x)** | `67.3Ki, 3144` → **`0 B, 0`** |
| `VM_MathCalls` | `270.04µ` | `74.06µ` | **-72.57% (3.65x)** | `91.7Ki, 6179` → **`0 B, 0`** |
| `VM_SmallTableFields` | `460.5µ` | `129.7µ` | **-71.84% (3.55x)** | `76.2Ki, 304` → **`0 B, 0`** |
| `VM_StringOps` | `100.52µ` | `29.86µ` | **-70.30% (3.37x)** | `33.2Ki, 1570` → **`0 B, 0`** |
| `VM_NumericForWithContext` | `208.75µ` | `63.92µ` | **-69.38% (3.27x)** | `232.3Ki, 929` → **`0 B, 0`** |
| `VM_NumericForSum` | `183.05µ` | `56.31µ` | **-69.24% (3.25x)** | `232.3Ki, 929` → **`0 B, 0`** |
| `VM_MetatableIndex` | `143.68µ` | `51.26µ` | **-64.32% (2.80x)** | `37.1Ki, 148` → **`0 B, 0`** |
| `VM_CallDense` | `136.01µ` | `49.25µ` | **-63.79% (2.76x)** | `44.8Ki, 179` → **`0 B, 0`** |
| `VM_TailCall` | `38.36µ` | `16.63µ` | **-56.66% (2.31x)** | `14.6Ki, 58` → **`0 B, 0`** |
| `VM_Fib20` | `1.090m` | `480.3µ` | **-55.93% (2.27x)** | `704 B, 2` → **`0 B, 0`** |
| `VM_ArrayReadWrite` | `50.37µ` | `23.65µ` | **-53.05% (2.13x)** | `29.3Ki, 117` → **`0 B, 0`** |
| `VM_NumericArith` | `692.8µ` | `344.7µ` | **-50.24% (2.01x)** | `388.7Ki, 6398` → **`0 B, 0`** |
| `VM_ClosureUpvalue` | `122.59µ` | `63.47µ` | **-48.23% (1.93x)** | `44.9Ki, 179` → **`0 B, 0`** |
| `VM_LuaCallsGo` | `64.32µ` | `38.52µ` | **-40.12% (1.67x)** | `21.5Ki, 1054` → `7.8Ki, 1000` |
| `VM_GoCallsLua` | `53.52n` | `40.51n` | **-24.31% (1.32x)** | `15 B, 1` → `8 B, 1` |
| **Geomean (19 VM benchmarks)** | **`122.4µ`** | **`39.40µ`** | **-67.82% (~3.11x)** | **15/19 at `0 B/op, 0 allocs/op`** |

With the optional unboxed Go APIs (`PushNumber` / `GetNumber`):

| Benchmark | `gopher-lua` (boxed) | `gluavm` (unboxed) | Speedup | Allocations |
|---|---:|---:|---:|---|
| `GoAPI_LuaCallsGoUnboxed` | `64.32µ` (`21.5Ki, 1054`) | `26.80µ` | **2.40x** | **`0 B/op, 0 allocs/op`** |
| `GoAPI_GoCallsLuaUnboxed` | `53.52n` (`15 B, 1`) | `27.36n` | **1.96x** | **`0 B/op, 0 allocs/op`** |

### Third-Party Benchmarks (vs `gopher-lua` and Native C Lua 5.1.5)

Measured on the same 8 P-cores (3-round interleaved median, SHA-256 output verified against C Lua 5.1.5 across all 12 scripts) using standard open-source Lua scripts from **The Computer Language Benchmarks Game (CLBG)** and **SciMark 2.0**:

| Suite | `Lua 5.1.5` (C) | `gopher-lua` (`75f4976`) | `gluavm` | `gluavm` vs `gopher-lua` | `gluavm` vs `Lua 5.1.5` |
|---|---:|---:|---:|---:|---:|
| **CLBG (11 matching scripts, geomean)**\* | `1.00x` | `0.33x` | **`0.77x`** | **2.30x** | **77%** (`78%` incl. `fannkuch`) |
| `partialsums` (`2000000`) | `0.495s` | `0.912s` | **`0.352s`** | **2.60x** | **1.41x** |
| `binary-trees` (`13`) | `0.440s` | `0.612s` | **`0.433s`** | **1.42x** | **1.02x** |
| `nbody` (`300000`) | `0.505s` | `2.210s` | **`0.521s`** | **4.24x** | **97%** |
| `fannkuch` (`9`)\* | `0.176s` | *(wrong output)* | **`0.189s`** | *(fixed)* | **93%** |
| `ray` (`6 128`) | `2.043s` | `6.741s` | **`2.312s`** | **2.92x** | **88%** |
| `recursive-fib` (`34`) | `0.357s` | `1.029s` | **`0.439s`** | **2.34x** | **81%** |
| `mandelbrot` (`800`) | `0.345s` | `1.186s` | **`0.446s`** | **2.66x** | **77%** |
| `array3d` (`150`) | `0.614s` | `2.001s` | **`0.863s`** | **2.32x** | **71%** |
| `spectral-norm` (`600`) | `0.548s` | `2.281s` | **`0.797s`** | **2.86x** | **69%** |
| `nsieve` (`9`) | `0.570s` | `1.887s` | **`0.876s`** | **2.15x** | **65%** |
| `fasta` (`300000`) | `0.161s` | `0.598s` | **`0.343s`** | **1.74x** | **47%** |
| `coroutine-ring` (`1000000`) | `0.059s` | `0.175s` | **`0.128s`** | **1.37x** | **46%** |
| **SciMark 2.0 (`-small`, composite MFLOPS)** | `83.61` | `27.16` | **`70.29`** | **2.59x** | **84%** |

\* Upstream `gopher-lua` produces an incorrect result on `fannkuch` due to a parallel-assignment compiler bug (see [docs/upstream-bugs.md](docs/upstream-bugs.md#11-parallel-assignment-silently-corrupts-data)); `gluavm` matches C Lua 5.1.5 bit-for-bit on all 12 scripts.

Reproduce the Go benchmarks locally:

```bash
go test -run=^$ -bench='^Benchmark(VM|GoAPI)_' -benchmem -benchtime=300ms -count=6 .
```

## Quick Start

Install the library:

```bash
go get github.com/slatebit/gluavm
```

Embed and run Lua scripts with zero-allocation Go ↔ Lua numeric calls:

```go
package main

import (
	"fmt"

	lua "github.com/slatebit/gluavm"
)

func main() {
	L := lua.NewState()
	defer L.Close()

	// Register a zero-allocation Go callback using the unboxed stack API.
	L.SetGlobal("lerp", L.NewFunction(func(L *lua.LState) int {
		a, _ := L.GetNumber(1)
		b, _ := L.GetNumber(2)
		t, _ := L.GetNumber(3)
		L.PushNumber(a + (b-a)*t)
		return 1
	}))

	if err := L.DoString(`
		local Vec = {}
		Vec.__index = Vec
		function Vec:blend(other, t)
			return lerp(self.x, other.x, t), lerp(self.y, other.y, t)
		end

		local a = setmetatable({ x = 0, y = 10 }, Vec)
		local b = setmetatable({ x = 100, y = 20 }, Vec)
		rx, ry = a:blend(b, 0.25)
	`); err != nil {
		panic(err)
	}

	fmt.Println(L.GetGlobal("rx"), L.GetGlobal("ry")) // 25 12.5
}
```

## Migrating from `gopher-lua`

Existing `gopher-lua` applications only need to change the import path:

```diff
- import lua "github.com/yuin/gopher-lua"
+ import lua "github.com/slatebit/gluavm"
```

All public types (`LState`, `LTable`, `LValue`, `LNumber`, `LString`, `LFunction`, `LUserData`, `LChannel`, `Options`, `P`, etc.), subpackages (`parse`, `ast`, `pm`), and extensions (`goto`, `channel`, `os.setenv`) remain source-compatible.

In addition to higher throughput and lower GC pressure, `gluavm` fixes long-standing upstream `gopher-lua` correctness and crash bugs—including silent parallel-assignment corruption (`t[i], x = x, t[i]`), `and` short-circuit assignment bugs, `pcall`/`break` upvalue-lifecycle corruption, and unrecovered Go panics in `CallByParam`, traceback formatting, and coroutine edge cases. See [docs/upstream-bugs.md](docs/upstream-bugs.md) for minimal reproducers and Lua 5.1.5 comparisons.

## Documentation

| Document | Description |
|---|---|
| **[Embedding Guide](docs/guide.md)** | Data model, Go ↔ Lua calls, unboxed fast paths, userdata types, Go modules, sandboxing, `context.Context` timeouts, precompiled bytecode sharing, coroutines, channels, state pooling, and options |
| **[Upstream Bug Fixes](docs/upstream-bugs.md)** | Catalog of upstream `gopher-lua` bugs fixed in `gluavm`, with reproducers and 3-way Lua 5.1.5 comparisons |
| **[Go Package Reference](https://pkg.go.dev/github.com/slatebit/gluavm)** | Generated GoDoc API documentation |
| **[Lua 5.1 Reference Manual](https://www.lua.org/manual/5.1/)** | Standard Lua 5.1 language and library specification |

## Compatibility & Operational Invariants

**Lua 5.1 scope**:
- Includes `goto` / `::label::` (Lua 5.2), `channel.*` for goroutine communication, and `os.setenv(name, value)`.
- Omits `string.dump`, `os.setlocale`, `package.loadlib`, `lua_Debug.namewhat`, and debug hooks; `collectgarbage()` triggers Go's `runtime.GC()`.

**Go embedder invariants** (required to keep internal shapes and inline caches sound):
- Treat compiled `*FunctionProto` values as immutable after `Compile`; when decoding via `encoding/gob`, always decode into a fresh zero-value `FunctionProto`.
- Always pass `*LTable` by pointer; never shallow-copy an `LTable` struct by value.
- Replace built-in functions by assigning a new `*LFunction` instead of mutating `fn.GFunction` in place.

## Standalone CLI

Install the `glua` command-line interpreter (accepts standard `lua` CLI flags):

```bash
go install github.com/slatebit/gluavm/cmd/glua@latest
```

## Development & Testing

`vm.go` and `state.go` are maintained directly as standard Go source files (no code-generation preprocessor).

```bash
go build ./...
go test -count=1 ./...
go test -race -count=1 ./...
go test -gcflags=all=-d=checkptr=2 -count=1 ./...
GOARCH=386 CGO_ENABLED=0 go test -count=1 ./...
```

See [CONTRIBUTING.md](.github/CONTRIBUTING.md) for contribution guidelines.

## License & Acknowledgments

MIT License — see [LICENSE](LICENSE).

`gluavm` originated as a fork of [yuin/gopher-lua](https://github.com/yuin/gopher-lua) (created by Yusuke Inuzuka) and retains its MIT license and Go API compatibility.
