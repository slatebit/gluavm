package lua

const (
	// BaseLibName is here for consistency; the base functions have no namespace/library.
	BaseLibName = ""
	// LoadLibName is here for consistency; the loading system has no namespace/library.
	LoadLibName = "package"
	// TabLibName is the name of the table Library.
	TabLibName = "table"
	// IoLibName is the name of the io Library.
	IoLibName = "io"
	// OsLibName is the name of the os Library.
	OsLibName = "os"
	// StringLibName is the name of the string Library.
	StringLibName = "string"
	// MathLibName is the name of the math Library.
	MathLibName = "math"
	// DebugLibName is the name of the debug Library.
	DebugLibName = "debug"
	// ChannelLibName is the name of the channel Library.
	ChannelLibName = "channel"
	// CoroutineLibName is the name of the coroutine Library.
	CoroutineLibName = "coroutine"
)

type luaLib struct {
	libName string
	libFunc LGFunction
}

var luaLibs = []luaLib{
	luaLib{LoadLibName, OpenPackage},
	luaLib{BaseLibName, OpenBase},
	luaLib{TabLibName, OpenTable},
	luaLib{IoLibName, OpenIo},
	luaLib{OsLibName, OpenOs},
	luaLib{StringLibName, OpenString},
	luaLib{MathLibName, OpenMath},
	luaLib{DebugLibName, OpenDebug},
	luaLib{ChannelLibName, OpenChannel},
	luaLib{CoroutineLibName, OpenCoroutine},
}

const numStdlibWatchedModules = 8

var stdlibWatchedModules = [numStdlibWatchedModules]string{
	TabLibName,
	IoLibName,
	OsLibName,
	StringLibName,
	MathLibName,
	DebugLibName,
	ChannelLibName,
	CoroutineLibName,
}

// stdlibWatchedGlobalKeys enumerates built-in global bindings eligible for stable-slot
// tracking in _G. It intentionally excludes _G, package, and arbitrary user globals.
var stdlibWatchedGlobalKeys = []string{
	"_VERSION", "_GOPHER_LUA_VERSION",
	"assert", "collectgarbage", "dofile", "error", "getfenv", "getmetatable",
	"ipairs", "load", "loadfile", "loadstring", "module", "newproxy", "next",
	"pairs", "pcall", "print", "rawequal", "rawget", "rawset", "require",
	"select", "_printregs", "setfenv", "setmetatable", "tonumber", "tostring",
	"type", "unpack", "xpcall",
}

func stdlibWatchedLibIndex(name string) int {
	switch name {
	case TabLibName:
		return 0
	case IoLibName:
		return 1
	case OsLibName:
		return 2
	case StringLibName:
		return 3
	case MathLibName:
		return 4
	case DebugLibName:
		return 5
	case ChannelLibName:
		return 6
	case CoroutineLibName:
		return 7
	default:
		return -1
	}
}

func (ls *LState) armStdlibWatchpoints(originalGlobal *LTable) {
	if ls.G == nil || originalGlobal == nil || ls.G.Global != originalGlobal {
		return
	}
	global := originalGlobal
	if global.record != nil || global.icID == 0 || len(global.nodes) == 0 {
		return
	}
	armedAny := false
	for _, key := range stdlibWatchedGlobalKeys {
		if global.armWatchedKey(key, nil) {
			armedAny = true
		}
	}
	var loaded *LTable
	if reg := ls.G.Registry; reg != nil {
		if lv := reg.rawGetStringHashV("_LOADED", hashString("_LOADED")); lv.isTable() {
			loaded = lv.table()
		}
	}
	if loaded != nil {
		for i, modName := range stdlibWatchedModules {
			mod := ls.G.openLibsCreated[i]
			if mod == nil {
				continue
			}
			h := hashString(modName)
			gv := global.rawGetStringHashV(modName, h)
			lv := loaded.rawGetStringHashV(modName, h)
			if gv.isTable() && lv.isTable() && gv.table() == mod && lv.table() == mod {
				if mod != global && mod.record == nil && mod.icID != 0 && len(mod.nodes) > 0 {
					if (mod.flags & tableFlagWatchedAll) == 0 {
						mod.flags |= tableFlagWatchedAll
						mod.ver++
					}
					if global.armWatchedKey(modName, mod) {
						armedAny = true
					}
				}
			}
		}
	}
	if armedAny {
		global.ver++
	}
}

// OpenLibs loads the built-in libraries. It is equivalent to running OpenLoad,
// then OpenBase, then iterating over the other OpenXXX functions in any order.
func (ls *LState) OpenLibs() {
	g := ls.G
	prev := false
	var originalGlobal *LTable
	if g != nil {
		prev = g.inOpenLibs
		g.inOpenLibs = true
		if !prev {
			originalGlobal = g.Global
			g.openLibsCreated = [numStdlibWatchedModules]*LTable{}
		}
	}
	defer func() {
		if g != nil {
			if !prev {
				g.openLibsCreated = [numStdlibWatchedModules]*LTable{}
			}
			g.inOpenLibs = prev
		}
	}()
	// NB: Map iteration order in Go is deliberately randomised, so must open Load/Base
	// prior to iterating.
	for _, lib := range luaLibs {
		ls.Push(ls.NewFunction(lib.libFunc))
		ls.Push(LString(lib.libName))
		ls.Call(1, 0)
	}
	if !prev {
		ls.armStdlibWatchpoints(originalGlobal)
	}
}
