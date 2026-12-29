package lua

import (
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFieldICInvalidationAndSafety(t *testing.T) {
	L := NewState()
	defer L.Close()

	code := `
		-- 1. Warm up IC on read & write, then delete key, then re-insert, then rehash.
		local t = { a = 1, b = 2 }
		local function readA(x) return x.a end
		local function writeA(x, v) x.a = v end
		local function readB(x) return x.b end

		for i = 1, 20 do
			writeA(t, i)
			assert(readA(t) == i)
			assert(readB(t) == 2)
		end

		-- Delete t.a -> must invalidate IC
		t.a = nil
		assert(readA(t) == nil)

		-- Attach __index / __newindex metatable dynamically after IC warm-up
		local niCalls = 0
		local mt = {
			__index = function(_, k) return "from_mt_" .. k end,
			__newindex = function(tbl, k, v)
				niCalls = niCalls + 1
				rawset(tbl, k, v * 10)
			end
		}
		setmetatable(t, mt)
		assert(readA(t) == "from_mt_a")
		writeA(t, 7)
		assert(niCalls == 1)
		assert(readA(t) == 70)

		-- Updating existing key should NOT invoke __newindex
		writeA(t, 8)
		assert(niCalls == 1)
		assert(readA(t) == 8)

		-- Force rehash with many new string keys -> must invalidate IC slots cleanly
		for i = 1, 200 do
			t["k_" .. i] = i
		end
		assert(readA(t) == 8)
		assert(readB(t) == 2)
		writeA(t, 99)
		assert(readA(t) == 99)

		-- 2. Updating a metatable's __index via IC write must clear nomm negative cache
		local obj = {}
		local mt2 = { dummy = 1 }
		setmetatable(obj, mt2)
		local function setIdx(m, f) m.__index = f end
		-- First read populates nomm negative cache for __index
		assert(obj.foo == nil)
		mt2.__index = { foo = 10 }
		assert(obj.foo == 10)
		setIdx(mt2, { foo = 20 })
		assert(obj.foo == 20)
		setIdx(mt2, { foo = 30 })
		assert(obj.foo == 30)

		-- 3. Global read/write IC invalidation
		gval = 1
		local function getG() return gval end
		local function setG(v) gval = v end
		for i = 1, 20 do
			setG(i)
			assert(getG() == i)
		end
		gval = nil
		assert(getG() == nil)
		gval = 123
		assert(getG() == 123)

		-- 4. Many distinct functions accessing many keys on the same table to exercise IC hash collisions
		local big = {}
		local fns = {}
		for i = 1, 400 do
			big["f" .. i] = i
			fns[i] = assert(loadstring("return function(x) return x.f" .. i .. " end"))()
		end
		for round = 1, 3 do
			for i = 1, 400 do
				assert(fns[i](big) == i)
			end
		end
	`
	if err := L.DoString(code); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
}

func TestTableInsertRemoveSparseAnyNodes(t *testing.T) {
	L := NewState()
	defer L.Close()

	code := `
		local t = {}
		t[33] = "ghost"
		for i = 1, 32 do t[i] = i end
		assert(#t == 33)

		-- Append must place at #t + 1 = 34 without duplicating key 33.
		table.insert(t, "real")
		assert(#t == 34)
		assert(t[33] == "ghost" and t[34] == "real")
		local seen = {}
		for k, v in pairs(t) do
			assert(not seen[k], "duplicate key in pairs: " .. tostring(k))
			seen[k] = v
		end
		assert(seen[33] == "ghost" and seen[34] == "real")

		-- Insert at position 1 with sparse key at boundary 33.
		local t2 = {}
		t2[33] = "tail"
		for i = 1, 32 do t2[i] = i end
		table.insert(t2, 1, "head")
		assert(#t2 == 34)
		assert(t2[1] == "head" and t2[2] == 1 and t2[33] == 32 and t2[34] == "tail")
		local seen2 = {}
		for k, v in pairs(t2) do
			assert(not seen2[k], "duplicate key in t2 pairs: " .. tostring(k))
			seen2[k] = v
		end

		-- Remove from sparse boundary table.
		local t3 = {}
		t3[33] = "last"
		for i = 1, 32 do t3[i] = i end
		assert(table.remove(t3) == "last")
		assert(#t3 == 32 and t3[33] == nil)
		assert(table.remove(t3, 1) == 1)
		assert(#t3 == 31 and t3[1] == 2 and t3[31] == 32)
	`
	if err := L.DoString(code); err != nil {
		t.Fatal(err)
	}
}

func TestTableSortAndConcatSparse(t *testing.T) {
	{
		L := NewState()
		defer L.Close()
		// table.sort with trailing nil, optional nil comparator, and sparse hash entries.
		if err := L.DoString(`
		-- Trailing nil must not crash table.sort; only 1..#t is sorted.
		local t1 = {3, 1, 2}
		t1[3] = nil
		table.sort(t1)
		assert(#t1 == 2 and t1[1] == 1 and t1[2] == 3 and t1[3] == nil)

		-- Explicit nil comparator is allowed in Lua 5.1 (uses default '<').
		local t2 = {5, 2, 4, 1}
		t2[4] = nil
		table.sort(t2, nil)
		assert(#t2 == 3 and t2[1] == 2 and t2[2] == 4 and t2[3] == 5 and t2[4] == nil)

		-- Custom comparator on table with trailing nil.
		table.sort(t2, function(a, b) return a > b end)
		assert(t2[1] == 5 and t2[2] == 4 and t2[3] == 2 and t2[4] == nil)

		-- Invalid 2nd argument still raises error even when #t <= 1.
		local ok = pcall(table.sort, {}, 123)
		assert(not ok, "expected type error for non-function comparator")

		-- Sparse table where #t spans into hash nodes (index 33 > default array growth limit 32).
		local ts = {}
		ts[33] = 1
		for i = 1, 32 do
			ts[i] = 40 - i
		end
		assert(#ts == 33)
		table.sort(ts)
		assert(#ts == 33 and ts[1] == 1 and ts[2] == 8 and ts[33] == 39,
			"sparse sort failed: ts[1]=" .. tostring(ts[1]) .. " ts[33]=" .. tostring(ts[33]))
		for i = 2, 33 do
			assert(ts[i - 1] <= ts[i], "not sorted at " .. i)
		end

		-- Sparse table with custom descending comparator (staying sparse across multiple buckets).
		local ts2 = {}
		ts2[100] = 0
		for i = 1, 99 do
			ts2[i] = i
		end
		assert(#ts2 == 100)
		table.sort(ts2, function(a, b) return a > b end)
		assert(ts2[1] == 99 and ts2[99] == 1 and ts2[100] == 0)
	`); err != nil {
			t.Fatal(err)
		}
	}

	// table.concat with explicit i, j on sparse table.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {}
			t[40] = "yes"
			assert(table.concat(t, "", 40, 40) == "yes", "got: " .. tostring(table.concat(t, "", 40, 40)))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}
}

func TestTableIterationUnderMutation(t *testing.T) {
	// Updating existing sparse keys during pairs(t) must not duplicate or skip entries.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {}
			t[50] = 50
			t[51] = 51
			t[60] = 60
			for i = 1, 32 do t[i] = i end
			local n = 0
			for k, v in pairs(t) do
				t[k] = v + 1
				n = n + 1
			end
			assert(n == 35, "expected 35 visits, got " .. tostring(n))
			assert(t[1] == 2 and t[32] == 33 and t[50] == 51 and t[51] == 52 and t[60] == 61)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// LTable.ForEach deleting the last non-string key must not panic.
	{
		L := NewState()
		tbl := L.NewTable()
		tbl.RawSet(LTrue, LTrue)
		tbl.ForEach(func(k, v LValue) {
			tbl.RawSet(k, LNil)
		})
		if tbl.RawGet(LTrue) != LNil {
			L.Close()
			t.Fatalf("expected key to be deleted")
		}
		L.Close()
	}

	// pairs() internal tagIter cursor must be transparent to debug.getlocal / debug.setlocal.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {one=1, two=2, three=3}
			local n = 0
			for k, v in pairs(t) do
				n = n + 1
				local name, actual = debug.getlocal(1, 5)
				assert(name == "(for control)" and actual == k,
					"got name=" .. tostring(name) .. " actual=" .. tostring(actual) .. " k=" .. tostring(k))
				debug.setlocal(1, 5, actual)
			end
			assert(n == 3, "expected 3 iterations, got " .. tostring(n))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// pairs() with table.remove() during string-key traversal must not skip remaining string keys.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {1, a = 2, b = 3}
			local count = 0
			for k in pairs(t) do
				count = count + 1
				if type(k) == "string" then
					table.remove(t)
				end
			end
			assert(count == 3, "expected 3 visits, got " .. tostring(count))

			-- 6 array elements + 150 string keys; remove array elements during string phase.
			local big = {}
			for i = 1, 6 do big[i] = i end
			for i = 1, 150 do big["k" .. i] = i end
			local n = 0
			for k in pairs(big) do
				n = n + 1
				if type(k) == "string" and #big > 0 then
					table.remove(big)
				end
			end
			assert(n == 156, "expected 156 visits, got " .. tostring(n))

			-- Also verify debug.getlocal after table.remove during string phase still recovers key.
			local function check_debug_after_remove()
				local t2 = {1, x = 10, y = 20}
				local n2 = 0
				for k in pairs(t2) do
					n2 = n2 + 1
					if type(k) == "string" then
						table.remove(t2)
						local name, actual = debug.getlocal(1, 5)
						assert(name == "(for control)" and actual == k,
							"got name=" .. tostring(name) .. " actual=" .. tostring(actual) .. " k=" .. tostring(k))
					end
				end
				assert(n2 == 3)
			end
			check_debug_after_remove()
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Manual next(t, k) after table.remove(t, k) shrinks array must continue into hash nodes.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {1, aa = 1, bb = 2}
			local k = next(t)
			assert(k == 1)
			table.remove(t, k)
			local seen = {}
			local cnt = 0
			k = next(t, k)
			while k ~= nil do
				seen[k] = t[k]
				cnt = cnt + 1
				k = next(t, k)
			end
			assert(cnt == 2 and seen.aa == 1 and seen.bb == 2, "got cnt=" .. tostring(cnt))
			assert(next({a = 1}, 999) == nil)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Deleting the last sparse integer key in hash nodes during manual next()
	// must terminate cleanly and not loop back into earlier hash entries.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {}
			t[40] = 4
			t.a = 1
			for i = 1, 33 do t[i] = i end
			local k
			local a = 0
			local n = 0
			for i = 1, 60 do
				k = next(t, k)
				if k == nil then break end
				n = n + 1
				if k == "a" then a = a + 1 end
				if k == 40 then t[k] = nil end
			end
			assert(a == 1 and n == 35, "expected a==1 n==35, got a=" .. tostring(a) .. " n=" .. tostring(n))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Stale dead scalar tombstones in hash nodes must not interfere with
	// next(t, k) after key k is later populated in tb.array and removed via table.remove.
	{
		L := NewState()
		if err := L.DoString(`
			-- Case A: intHashCount == 0 (string key only) with stale tombstone for 40
			local t1 = {a = 1}
			t1[40] = 1
			t1[40] = nil
			for i = 1, 40 do t1[i] = i end
			local k1
			for i = 1, 40 do k1 = next(t1, k1) end
			assert(k1 == 40 and table.remove(t1) == 40)
			local nk1, nv1 = next(t1, k1)
			assert(nk1 == "a" and nv1 == 1, "case A got " .. tostring(nk1) .. "," .. tostring(nv1))

			-- Case B: intHashCount == 0 (unrelated bool key) with stale tombstone for 40
			local t2 = {a = 1, [true] = 9}
			t2[40] = 1
			t2[40] = nil
			for i = 1, 40 do t2[i] = i end
			local k2
			for i = 1, 40 do k2 = next(t2, k2) end
			assert(k2 == 40 and table.remove(t2) == 40)
			local nk2, nv2 = next(t2, k2)
			assert(nk2 == "a" and nv2 == 1, "case B got " .. tostring(nk2) .. "," .. tostring(nv2))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Deleting a sparse integer key then a pointer key in hash nodes
	// during manual next() must preserve traversal termination without looping back.
	{
		L := NewState()
		if err := L.DoString(`
			local u, t = {}, {}
			t[40] = 1
			t.a = 1
			t[u] = 2
			for i = 1, 33 do t[i] = i end

			local k
			local count = 0
			for i = 1, 60 do
				k = next(t, k)
				if k == nil then break end
				if k == "a" then count = count + 1 end
				if k == 40 then
					t[40] = nil
					t[u] = nil
				end
			end
			assert(count == 1, "expected count == 1, got " .. tostring(count))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// New #6 (P2): pairs hidden tagIter must not leak when iterator is swapped via debug.setlocal
	// or when current pointer key is deleted with integer tombstones remaining.
	{
		L := NewState()
		if err := L.DoString(`
			local t = {x = 1}
			local seen
			local function iter(_, k) seen = k end
			for k, v in pairs(t) do
				debug.setlocal(1, 4, iter)
			end
			assert(seen == "x", "expected seen=='x', got " .. tostring(seen))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		if err := L.DoString(`
			local u = {}
			local t = {[u] = 1, [100] = 1}
			t[100] = nil
			local matched = false
			for k in pairs(t) do
				t[k] = nil
				local name, actual = debug.getlocal(1, 6)
				assert(name == "(for control)", "expected (for control), got " .. tostring(name))
				matched = (actual == u)
			end
			assert(matched == true, "expected debug.getlocal to return u")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// pairs() stores real Lua keys in (for control) at all times;
	// replacing (for state), rehashing, tombstone reuse, shadowing loop var k, and deleting
	// the last string key with other live hash entries must all remain 100% consistent.
	{
		L := NewState()
		if err := L.DoString(`
			-- (a) Replace (for state) with nil and another table
			local t = {a = 1, b = 2, c = 3}
			local other = {x = 10, y = 20, z = 30}
			for k, v in pairs(t) do
				local orig = k
				k = "SHADOWED"
				for i = 1, 20 do
					if debug.getlocal(1, i) == "(for state)" then
						debug.setlocal(1, i, nil)
					end
				end
				for i = 1, 20 do
					local n, cv = debug.getlocal(1, i)
					if n == "(for control)" then
						assert(cv == orig and type(cv) == "string", "nil state leaked: " .. tostring(cv) .. " (" .. type(cv) .. ")")
					end
				end
				for i = 1, 20 do
					if debug.getlocal(1, i) == "(for state)" then
						debug.setlocal(1, i, other)
					end
				end
				for i = 1, 20 do
					local n, cv = debug.getlocal(1, i)
					if n == "(for control)" then
						assert(cv == orig, "other table leaked: " .. tostring(cv))
					end
				end
				break
			end

			-- (b) hash rehash + tombstone reuse + swap (for generator)
			local t2 = {a = 1, b = 2, c = 3}
			local passedToCustom
			local function customIter(_, ctrl) passedToCustom = ctrl end
			local expectedOrig
			for k, v in pairs(t2) do
				expectedOrig = k
				t2[k] = nil
				for j = 1, 20 do t2["new" .. j] = j end
				for i = 1, 20 do
					local n, cv = debug.getlocal(1, i)
					if n == "(for control)" then
						assert(cv == expectedOrig, "rehash mutated (for control): want " .. tostring(expectedOrig) .. " got " .. tostring(cv))
					elseif n == "(for generator)" then
						debug.setlocal(1, i, customIter)
					end
				end
			end
			assert(passedToCustom == expectedOrig, "customIter got " .. tostring(passedToCustom) .. " want " .. tostring(expectedOrig))

			-- (c) Deleting last string key while non-string hash entries remain must visit them.
			local t3 = {a = 1, [true] = 99}
			local sawTrue = false
			for k, v in pairs(t3) do
				if k == "a" then t3.a = nil end
				if k == true and v == 99 then sawTrue = true end
			end
			assert(sawTrue, "failed to visit non-string hash key after deleting last string key")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// nextV must not treat never-existed integer keys 1..cap(array) as deleted array keys,
	// and inserting a new hash key must clear residual removedHigh state.
	{
		L := NewState()
		for _, tb := range []*LTable{L.NewTable(), L.CreateTable(32, 0)} {
			tb.RawSetString("a", LNumber(1))
			if nk, nv := tb.Next(LNumber(1)); nk != LNil || nv != LNil {
				L.Close()
				t.Fatalf("expected (nil, nil) for fresh table.Next(1), got (%v, %v)", nk, nv)
			}
		}
		if err := L.DoString(`
			local t = {}
			for i = 1, 100 do t[i] = i end
			for i = 100, 3, -1 do table.remove(t) end
			t.a = 99
			local nk1, nv1 = next(t, 50)
			assert(nk1 == nil and nv1 == nil, "expected nil for next(shrunk, 50), got " .. tostring(nk1))
			local nk2, nv2 = next(t, 101)
			assert(nk2 == nil and nv2 == nil, "expected nil for never-existed next(t, 101), got " .. tostring(nk2))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Hash nodes released when hashCount reaches 0 (no large string key GC retention).
	{
		L := NewState()
		tb := L.NewTable()
		for i := 0; i < 64; i++ {
			tb.RawSetString(fmt.Sprintf("key_%d_%s", i, strings.Repeat("x", 1024)), LNumber(i))
		}
		for i := 0; i < 64; i++ {
			tb.RawSetString(fmt.Sprintf("key_%d_%s", i, strings.Repeat("x", 1024)), LNil)
		}
		if tb.hashCount != 0 || tb.nodes != nil {
			L.Close()
			t.Fatalf("expected nodes == nil when hashCount == 0, got hashCount=%d len=%d", tb.hashCount, len(tb.nodes))
		}
		L.Close()
	}

	// Consecutive table.remove during pairs must not drop hash keys,
	// 2^32+k must not truncate to match array indices, and never-existed keys must return nil.
	{
		L := NewState()
		if err := L.DoString(`
			-- Consecutive tail removes + updating existing string field
			local t = {1, 2, 3, 4, 5, a = 1}
			local seen = {}
			for k in pairs(t) do
				seen[#seen+1] = tostring(k)
				if k == 5 then
					table.remove(t)
					table.remove(t)
					t.a = 99
				end
			end
			assert(table.concat(seen, ",") == "1,2,3,4,5,a", "got " .. table.concat(seen, ","))

			-- Consecutive tail removes with sparse hash key
			local t2 = {1, 2, 3, 4, 5}
			t2[100] = "x"
			local seen2 = {}
			for k in pairs(t2) do
				seen2[#seen2+1] = tostring(k)
				if k == 5 then table.remove(t2); table.remove(t2) end
			end
			assert(table.concat(seen2, ",") == "1,2,3,4,5,100", "got " .. table.concat(seen2, ","))

			-- 64-bit truncation check (2^32 + 3 must not match array index 3)
			local t3 = {1, 2, 3, a = 1}
			table.remove(t3)
			local nk3, nv3 = next(t3, 4294967296 + 3)
			assert(nk3 == nil and nv3 == nil, "2^32+3 matched: " .. tostring(nk3))

			-- Residual removedHigh cleared on new string key insert
			local t4 = {1, 2, 3, 4, 5}
			table.remove(t4)
			t4.a = 1
			local nk4, nv4 = next(t4, 5)
			assert(nk4 == nil and nv4 == nil, "residual removedHigh matched: " .. tostring(nk4))

			-- Deleting a hash key while another hash key survives: never_existed returns nil,
			-- and deleting the current key during pairs visits all surviving keys without loss.
			local t5 = {a = 1, [true] = 2}
			t5.a = nil
			local nk5a, nv5a = next(t5, "never_existed")
			assert(nk5a == nil and nv5a == nil, "never_existed matched: " .. tostring(nk5a))

			local t6 = {a = 1, [true] = 2}
			local sawTrue = false
			for k in pairs(t6) do
				if k == "a" then t6.a = nil end
				if k == true then sawTrue = true end
			end
			assert(sawTrue, "failed to visit surviving key true after deleting 'a'")
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}
}

func TestTableMaxArrayIndexAndUnifiedStorage(t *testing.T) {
	// OP_SETTABLEI must respect lowered MaxArrayIndex.
	{
		oldMax := MaxArrayIndex
		MaxArrayIndex = 8
		defer func() { MaxArrayIndex = oldMax }()
		L := NewState()
		if err := L.DoString(`
			local t = {}
			t[8] = "ok"
			assert(t[8] == "ok" and rawget(t, 8) == "ok", "got " .. tostring(rawget(t, 8)))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// MaxArrayIndex enforced across table.insert (appendV/insertV), OP_SETTABLEI, OP_GETTABLEI, rawget, pairs.
	func() {
		oldMax := MaxArrayIndex
		MaxArrayIndex = 4
		defer func() { MaxArrayIndex = oldMax }()
		L := NewState()
		defer L.Close()
		if err := L.DoString(`
			local t = {1, 2, 3}
			table.insert(t, 4)
			t[4] = 100
			assert(t[4] == 100 and rawget(t, 4) == 100, "mismatch: " .. tostring(t[4]) .. "," .. tostring(rawget(t, 4)))
			local seen = {}
			local count = 0
			for k, v in pairs(t) do
				assert(seen[k] == nil, "duplicate key " .. tostring(k))
				seen[k] = v
				count = count + 1
			end
			assert(count == 4 and seen[1] == 1 and seen[2] == 2 and seen[3] == 3 and seen[4] == 100)

			local t2 = {1, 2, 3}
			table.insert(t2, 2, 99)
			assert(t2[1] == 1 and t2[2] == 99 and t2[3] == 2 and t2[4] == 3 and rawget(t2, 4) == 3)
			local c2 = 0
			for _ in pairs(t2) do c2 = c2 + 1 end
			assert(c2 == 4)
		`); err != nil {
			t.Fatal(err)
		}
	}()

	// table.remove with trailing nil must behave identically for pure arrays and mixed tables,
	// without disturbing non-nil entries beyond an internal hole.
	{
		L := NewState()
		if err := L.DoString(`
			local a = {1, 2, 3}
			a[3] = nil
			local b = {1, 2, 3}
			b[3] = nil
			b[true] = 11
			assert(#a == 2 and #b == 2)
			assert(table.remove(a) == 2 and table.remove(b) == 2)
			assert(#a == 1 and a[1] == 1 and a[2] == nil)
			assert(#b == 1 and b[1] == 1 and b[2] == nil and b[true] == 11)

			-- Preserve non-nil element after internal hole.
			local c = {1, nil, 3, 4}
			c[4] = nil
			assert(#c == 1, "expected #c==1, got " .. tostring(#c))
			local rc = table.remove(c)
			assert(rc == 1, "expected rc==1, got " .. tostring(rc))
			assert(c[1] == nil and c[3] == 3, "c[1]=" .. tostring(c[1]) .. " c[3]=" .. tostring(c[3]))
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// Dynamic MaxArrayIndex reduction after table creation keeps all access paths
	// (t[3], t[k], rawget, unpack, table.concat, next) consistent with no duplicate keys or loop.
	func() {
		old := MaxArrayIndex
		defer func() { MaxArrayIndex = old }()
		L := NewState()
		defer L.Close()
		if err := L.DoString(`t = {1, 2, 3, 4}; k = 3`); err != nil {
			t.Fatal(err)
		}
		MaxArrayIndex = 3
		if err := L.DoString(`
			assert(t[3] == 3 and t[k] == 3 and rawget(t, k) == 3 and unpack(t, 3, 3) == 3)
			t[3] = 100
			assert(t[3] == 100 and t[k] == 100 and rawget(t, k) == 100 and unpack(t, 3, 3) == 100 and table.concat(t, ",", 3, 3) == "100")
			t[k] = 900
			assert(t[3] == 900 and t[k] == 900 and rawget(t, k) == 900 and unpack(t, 3, 3) == 900)
			local seen = {}
			local cnt = 0
			local nk
			for i = 1, 10 do
				nk = next(t, nk)
				if nk == nil then break end
				assert(seen[nk] == nil, "duplicate/looped key " .. tostring(nk))
				seen[nk] = t[nk]
				cnt = cnt + 1
			end
			assert(cnt == 4 and seen[3] == 900 and seen[4] == 4)
		`); err != nil {
			t.Fatal(err)
		}
	}()

	// table.insert (append and positional) on tables with internal holes
	// and trailing nils must behave identically for pure arrays and mixed tables (matching #t / Lua 5.1).
	{
		L := NewState()
		if err := L.DoString(`
			local function check(pos)
				local a = {1, nil, 3, 4}
				a[4] = nil
				local b = {1, nil, 3, 4}
				b[4] = nil
				b[true] = 8
				assert(#a == #b)
				if pos == nil then
					table.insert(a, 55)
					table.insert(b, 55)
				else
					table.insert(a, pos, 55)
					table.insert(b, pos, 55)
				end
				assert(#a == #b, "len mismatch for pos=" .. tostring(pos) .. ": " .. #a .. " vs " .. #b)
				for i = 1, 5 do
					assert(a[i] == b[i], "slot " .. i .. " mismatch for pos=" .. tostring(pos) .. ": " .. tostring(a[i]) .. " vs " .. tostring(b[i]))
				end
			end
			check(nil)
			check(1)
			check(2)
			check(3)
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		L.Close()
	}

	// RawSetH / RawGetH must share unified integer storage with RawSetInt (no duplicates or Next infinite loop).
	{
		L := NewState()
		tb := L.NewTable()
		tb.RawSetInt(30, LNumber(30))
		tb.RawSetInt(33, LNumber(33))
		tb.RawSetString("s", LString("sv"))
		tb.RawSetH(LNumber(9), LString("from_RawSetH"))
		steps := 0
		for k, _ := tb.Next(LNil); k != LNil; k, _ = tb.Next(k) {
			steps++
			if steps > 10 {
				L.Close()
				t.Fatalf("tb.Next() infinite loop after RawSetH(LNumber(9))")
			}
		}
		if steps != 4 {
			L.Close()
			t.Fatalf("expected 4 keys in Next(), got %d", steps)
		}
		tb.RawSetInt(9, LString("from_RawSetInt"))
		if tb.RawGetH(LNumber(9)) != LString("from_RawSetInt") || tb.RawGetInt(9) != LString("from_RawSetInt") {
			L.Close()
			t.Fatalf("RawGetH/RawGetInt mismatch: %v vs %v", tb.RawGetH(LNumber(9)), tb.RawGetInt(9))
		}
		seen9 := 0
		tb.ForEach(func(k, v LValue) {
			if k == LNumber(9) {
				seen9++
			}
		})
		if seen9 != 1 {
			L.Close()
			t.Fatalf("expected key 9 once in ForEach, got %d", seen9)
		}
		L.Close()
	}

	// RawSetInt/RawGetInt with extreme int bounds (math.MaxInt / math.MinInt) must stay consistent with RawGet.
	{
		L := NewState()
		tb := L.NewTable()
		tb.RawSetInt(math.MaxInt, LString("max"))
		if got := tb.RawGetInt(math.MaxInt); got != LString("max") {
			L.Close()
			t.Fatalf("RawGetInt(math.MaxInt) = %v, want %q", got, "max")
		}
		if got := tb.RawGet(LNumber(math.MaxInt)); got != LString("max") {
			L.Close()
			t.Fatalf("RawGet(LNumber(math.MaxInt)) = %v, want %q", got, "max")
		}
		tb.RawSetInt(math.MinInt, LString("min"))
		if got := tb.RawGetInt(math.MinInt); got != LString("min") {
			L.Close()
			t.Fatalf("RawGetInt(math.MinInt) = %v, want %q", got, "min")
		}
		tb.RawSetInt(math.MaxInt, LNil)
		tb.RawSetInt(math.MinInt, LNil)
		if tb.hashCount != 0 || tb.intHashCount != 0 || tb.nodes != nil {
			L.Close()
			t.Fatalf("expected clean hash release after deleting extreme int keys, got hashCount=%d intHashCount=%d", tb.hashCount, tb.intHashCount)
		}
		L.Close()
	}

	// Popping dense arrays with Remove(-1) must shrink len(tb.array) back to 0 so
	// subsequent Len(), Next(nil), and ForEach() stay O(1).
	{
		L := NewState()
		tb := L.NewTable()
		const n = 20000
		for i := 1; i <= n; i++ {
			tb.Append(LNumber(i))
		}
		for i := n; i >= 1; i-- {
			got := tb.Remove(-1)
			if got != LNumber(i) {
				L.Close()
				t.Fatalf("Remove(-1) at step %d = %v, want %d", i, got, i)
			}
		}
		if tb.arrayLen() != 0 {
			L.Close()
			t.Fatalf("expected tb.arrayLen() == 0 after popping all elements, got %d", tb.arrayLen())
		}
		if nk, nv := tb.Next(LNil); nk != LNil || nv != LNil {
			L.Close()
			t.Fatalf("expected (nil, nil) from Next(nil) on emptied table, got (%v, %v)", nk, nv)
		}
		L.Close()
	}
}

func TestTableFieldICAndMetatableConcurrency(t *testing.T) {
	// Pointer-free fieldIC must not pin cached tables/userdata across Go GC.
	{
		L := NewState()
		var finalized int32
		L.SetGlobal("make_tracked", L.NewFunction(func(L *LState) int {
			ud := L.NewUserData()
			obj := new(int)
			runtime.SetFinalizer(obj, func(_ *int) {
				atomic.StoreInt32(&finalized, 1)
			})
			ud.Value = obj
			L.Push(ud)
			return 1
		}))
		if err := L.DoString(`
			local function touch(t) return t.x end
			local t = { x = 1, ud = make_tracked() }
			assert(touch(t) == 1)
			assert(touch(t) == 1)
			t = nil
		`); err != nil {
			L.Close()
			t.Fatal(err)
		}
		// Run Go GC WITHOUT calling Lua collectgarbage() or L.Close().
		for i := 0; i < 10 && atomic.LoadInt32(&finalized) == 0; i++ {
			runtime.GC()
			time.Sleep(5 * time.Millisecond)
		}
		if atomic.LoadInt32(&finalized) == 0 {
			L.Close()
			t.Fatalf("fieldIC pinned cached table/userdata across Go GC")
		}
		L.Close()
	}

	// Write-maintained nomm: concurrent read-only shared metatable across multiple LStates.
	{
		protoState := NewState()
		sharedMT := protoState.NewTable()
		sharedMT.RawSetString("marker", LNumber(1))
		protoState.Close()

		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				L := NewState()
				defer L.Close()
				L.SetGlobal("sharedMT", sharedMT)
				if err := L.DoString(`
					local t = setmetatable({ a = 1 }, sharedMT)
					for i = 1, 200 do
						local v = t.missing
						assert(v == nil)
						t.a = i
					end
					assert(#t == 0 and t.a == 200)
				`); err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}
}
