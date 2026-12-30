# gluavm

<a href="docs/assets/gluavm.png"><img align="right" src="docs/assets/gluavm.svg" alt="gluavm logo" width="96" height="96"></a>
[![Go Reference](https://pkg.go.dev/badge/github.com/slatebit/gluavm.svg)](https://pkg.go.dev/github.com/slatebit/gluavm)
[![CI](https://github.com/slatebit/gluavm/actions/workflows/test.yaml/badge.svg)](https://github.com/slatebit/gluavm/actions/workflows/test.yaml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**gluavm** is a high-performance, low-allocation Lua 5.1 (+ Lua 5.2 `goto`) virtual machine and compiler written in pure Go—with **zero cgo**, **zero JIT**, and **zero external dependencies**.

Designed as a drop-in replacement for [`yuin/gopher-lua`](https://github.com/yuin/gopher-lua), `gluavm` replaces the core execution engine, value representation, table layout, and inline caching architecture to reach **93%–105% of native C Lua 5.1.5 speed** (and **2.8x–3.5x faster than `gopher-lua`**) while keeping Go API compatibility and eliminating hot-path allocations.

## Why gluavm?

| Area | Upstream `gopher-lua` | `gluavm` |
|---|---|---|
| **Value representation** | Boxed `LValue` interface on every register, upvalue, and table slot | **16-byte Go-GC-safe tagged value** (`tvalue`) internally; zero interface boxing on hot paths |
| **Table storage** | Dual Go `map`s (`dict` + `strdict`) + array slice | **112-byte Shape-backed `LTable`**: compact GC-free typed arrays (`[]uint64` / `[]uint8`) + compile-time & dynamic hidden classes (shapes) + unified open-addressing hash fallback |
| **Field, global & OOP dispatch** | Map lookup + metatable chain walk on every access | **32-byte pointer-free inline cache**: Dictionary, 2-way Shape (with missing-slot cache), dynamic Shape transitions, 2-way self-index prototype method IC, and table-level stable slots + fused `OP_GETGLOBALKS` global field access |
| **VM dispatch & calls** | Closure-based dispatch, interface-boxed frames, per-step checks | Slim single-loop specialized bytecode VM (`624 B` stack frame), devirtualized call-frame stack, lightweight coroutines, upfront frame capacity checks, amortized `context.Context` checks |
| **Iteration, I/O & built-ins** | Allocates closure/iterators and boxes numbers on `pairs`/`ipairs`/`math`/`string`; unbuffered `io.stdout` | **Zero-allocation** pointer-free `pairs`/`ipairs` cursor caches, zero-alloc typed `table.sort`, buffered `io.stdout`, and fast-path built-in dispatch |
| **Go ↔ Lua boundary** | Boxed `LValue` only | Compatible `LValue` API + optional **zero-allocation unboxed APIs** (`PushNumber`/`GetNumber`, `PushString`/`GetString`, `PushBool`/`GetBool`) |
| **Lua 5.1 correctness** | Multiple silent data-corruption & host-panic bugs | Fixes parallel-assignment corruption, `and` short-circuit bugs, upvalue-lifecycle corruption, and Go host panics ([details](docs/upstream-bugs.md)) |

All optimizations stay 100% standard pure Go: compiles on 64-bit and 32-bit targets and passes `go test -race` and `-gcflags=all=-d=checkptr=2`.

## Performance

### Core VM Benchmarks (vs `yuin/gopher-lua`)

Measured back-to-back against upstream `yuin/gopher-lua` (`75f4976`) on Windows amd64 (`13th Gen Intel Core i9-13900HX`, pinned to all 8 P-cores / `GOMAXPROCS=16`, Go 1.23.8, `benchstat` over 6 runs with `-benchtime=300ms`; all 19 core VM benchmarks `p=0.002`):

| Benchmark | `gopher-lua` (`sec/op`) | `gluavm` (`sec/op`) | Speedup | `gopher-lua` → `gluavm` (`B/op`, `allocs/op`) |
|---|---:|---:|---:|---|
| `VM_IPairs` | `69.42µ` | `7.10µ` | **-89.78% (9.78x)** | `23.3Ki, 2030` → **`0 B, 0`** |
| `VM_Pairs` | `299.70µ` | `32.30µ` | **-89.22% (9.28x)** | `24.9Ki, 99` → **`0 B, 0`** |
| `VM_TableCreatePopulate` | `340.18µ` | `55.86µ` | **-83.58% (6.09x)** | `476.4Ki, 8092` → `109.4Ki, 1000` (-77.0% B, -87.6% allocs) |
| `VM_NumericArith` | `689.0µ` | `124.4µ` | **-81.95% (5.54x)** | `388.6Ki, 6398` → **`0 B, 0`** |
| `VM_MathCalls` | `298.17µ` | `66.93µ` | **-77.55% (4.45x)** | `91.7Ki, 6179` → **`0 B, 0`** |
| `VM_MetatableAdd` | `372.55µ` | `86.77µ` | **-76.71% (4.29x)** | `403.7Ki, 5552` → `109.4Ki, 1000` (-72.9% B, -82.0% allocs) |
| `VM_StringOps` | `111.47µ` | `26.95µ` | **-75.82% (4.14x)** | `33.2Ki, 1570` → **`0 B, 0`** |
| `VM_SmallTableFields` | `453.1µ` | `112.7µ` | **-75.13% (4.02x)** | `76.2Ki, 304` → **`0 B, 0`** |
| `VM_BuiltinCalls` | `386.12µ` | `99.05µ` | **-74.35% (3.90x)** | `67.3Ki, 3144` → **`0 B, 0`** |
| `VM_NumericForSum` | `196.03µ` | `53.18µ` | **-72.87% (3.69x)** | `232.3Ki, 929` → **`0 B, 0`** |
| `VM_NumericForWithContext` | `200.82µ` | `54.66µ` | **-72.78% (3.67x)** | `232.3Ki, 929` → **`0 B, 0`** |
| `VM_MetatableIndex` | `138.77µ` | `53.67µ` | **-61.32% (2.59x)** | `37.1Ki, 148` → **`0 B, 0`** |
| `VM_ArrayReadWrite` | `48.85µ` | `19.07µ` | **-60.96% (2.56x)** | `29.3Ki, 117` → **`0 B, 0`** |
| `VM_CallDense` | `106.98µ` | `42.55µ` | **-60.23% (2.51x)** | `44.8Ki, 179` → **`0 B, 0`** |
| `VM_TailCall` | `37.91µ` | `15.17µ` | **-59.97% (2.50x)** | `14.6Ki, 58` → **`0 B, 0`** |
| `VM_Fib20` | `1.077m` | `437.7µ` | **-59.37% (2.46x)** | `704 B, 2` → **`0 B, 0`** |
| `VM_ClosureUpvalue` | `116.13µ` | `54.23µ` | **-53.30% (2.14x)** | `44.9Ki, 179` → **`0 B, 0`** |
| `VM_LuaCallsGo` | `74.95µ` | `40.25µ` | **-46.29% (1.86x)** | `21.5Ki, 1054` → `7.8Ki, 1000` |
| `VM_GoCallsLua` | `54.64n` | `47.02n` | **-13.95% (1.16x)** | `15 B, 1` → `8 B, 0` |
| **Geomean (19 VM benchmarks)** | **`123.9µ`** | **`35.18µ`** | **-71.60% (~3.52x)** | **15/19 at `0 B/op, 0 allocs/op`** |

With the optional unboxed Go APIs (`PushNumber` / `GetNumber`):

| Benchmark | `gopher-lua` (boxed) | `gluavm` (unboxed) | Speedup | Allocations |
|---|---:|---:|---:|---|
| `GoAPI_LuaCallsGoUnboxed` | `74.95µ` (`21.5Ki, 1054`) | `26.48µ` | **2.83x** | **`0 B/op, 0 allocs/op`** |
| `GoAPI_GoCallsLuaUnboxed` | `54.64n` (`15 B, 1`) | `28.75n` | **1.90x** | **`0 B/op, 0 allocs/op`** |

### Third-Party Benchmarks (vs `gopher-lua` and Native C Lua 5.1.5)

Measured on the same 8 P-cores (3-round interleaved median, SHA-256 output verified against C Lua 5.1.5 across all 12 scripts) using standard open-source Lua scripts from **The Computer Language Benchmarks Game (CLBG)** and **SciMark 2.0**:

| Suite | `Lua 5.1.5` (C) | `gopher-lua` (`75f4976`) | `gluavm` | `gluavm` vs `gopher-lua` | `gluavm` vs `Lua 5.1.5` |
|---|---:|---:|---:|---:|---:|
| **CLBG (11 matching scripts, geomean)**\* | `1.00x` | `0.33x` | **`0.93x`** | **2.83x** | **93%** (`94%` incl. `fannkuch`) |
| `partialsums` (`2000000`) | `0.521s` | `1.268s` | **`0.373s`** | **3.40x** | **1.40x** |
| `nsieve` (`9`) | `0.588s` | `1.778s` | **`0.506s`** | **3.51x** | **1.16x** |
| `fannkuch` (`9`)\* | `0.185s` | *(wrong output)* | **`0.180s`** | *(fixed)* | **1.03x** |
| `nbody` (`300000`) | `0.535s` | `2.530s` | **`0.526s`** | **4.81x** | **1.02x** |
| `ray` (`6 128`) | `2.078s` | `7.649s` | **`2.210s`** | **3.46x** | **94%** |
| `mandelbrot` (`800`) | `0.359s` | `1.185s` | **`0.385s`** | **3.08x** | **93%** |
| `spectral-norm` (`600`) | `0.529s` | `1.793s` | **`0.590s`** | **3.04x** | **90%** |
| `fasta` (`300000`) | `0.161s` | `0.527s` | **`0.185s`** | **2.85x** | **87%** |
| `array3d` (`150`) | `0.625s` | `2.029s` | **`0.741s`** | **2.74x** | **84%** |
| `binary-trees` (`13`) | `0.455s` | `0.848s` | **`0.545s`** | **1.55x** | **83%** |
| `recursive-fib` (`34`) | `0.350s` | `0.937s` | **`0.426s`** | **2.20x** | **82%** |
| `coroutine-ring` (`1000000`) | `0.064s` | `0.176s` | **`0.092s`** | **1.91x** | **69%** |
| **SciMark 2.0 (`-small`, composite MFLOPS)** | `85.25` | `29.79` | **`89.70`** | **3.01x** | **1.05x** |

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
