//  Copyright (c) 2023 Uber Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package functioncontracts

import (
	"go/token"

	"go.uber.org/nilaway/util/typeshelper"
	"golang.org/x/tools/go/ssa"
)

// _maxNumTablesPerBlock is the maximum number of nilnessTables that we will keep for each block.
// If the number of nilnessTables exceeds this number, we will stop analyzing the function and
// infer nothing, out of performance consideration.
const _maxNumTablesPerBlock = 1024

// inferContracts infers function contracts for a function if it has no contracts written. It
// returns a list of inferred contracts, which may be empty if no contract is inferred but is never
// nil.
func inferContracts(fn *ssa.Function) Contracts {
	retInstrs := getReturnInstrs(fn) // TODO: Consider *ssa.Panic
	var scope nilnessScope
	emptyTable := scope.emptyTable()
	// If every return is intrinsically nonnil, deriveContracts would suppress the
	// redundant nonnil->nonnil contract. Skip dataflow analysis in that case.
	allReturnsNonnil := true
	for _, ret := range retInstrs {
		if emptyTable.nilnessOf(ret.Results[0]) != isnonnil {
			allReturnsNonnil = false
			break
		}
	}
	if allReturnsNonnil {
		return nil
	}

	// No need of an expensive dataflow analysis if we can derive contracts from the return
	// instructions directly.
	if ctrs := deriveContracts(retInstrs, fn, emptyTable, nil); len(ctrs) != 0 {
		return ctrs
	}

	param := contractParam(fn)

	// Add the entry block (and the recover block, if any) to the queue.
	blocks := make([]nilnessTableSet, len(fn.Blocks))
	queue := []*ssa.BasicBlock{fn.Blocks[0]}
	if fn.Recover != nil {
		queue = append(queue, fn.Recover)
	}
	var staged []nilnessTable

	// Visit every block in the queue.
	for len(queue) > 0 {
		b := queue[0]
		queue = queue[1:]

		if b == fn.Blocks[0] || b == fn.Recover {
			staged = append(staged, emptyTable)
		}

		// In Go SSA, all *ssa.Phi instructions appear contiguously at the start of b.Instrs.
		hasPhis := len(b.Instrs) > 0
		if hasPhis {
			_, hasPhis = b.Instrs[0].(*ssa.Phi)
		}

		// Propagate nilnessTables from predecessors into staged tables before committing
		// to blocks[b.Index], keeping tables stored in sets immutable (even on self-loops).
		for edgeIdx, pred := range b.Preds {
			src := blocks[pred.Index].tables()
			if len(src) == 0 {
				// Skip any predecessor that has not been reached along a feasible path.
				continue
			}
			cond := decodeBranch(pred)
			for _, table := range src {
				val, nn, ok := evalBranch(b, cond, table)
				if !ok {
					// Conflict found when extending this table; drop it.
					continue
				}
				nTable := table
				cloned := false
				if val != nil {
					nTable = nTable.clone()
					cloned = true
					nTable.learnBranchFact(val, nn)
				}
				if hasPhis {
					// Transfer nilness for each phi instruction in order.
					for _, instr := range b.Instrs {
						phi, ok := instr.(*ssa.Phi)
						if !ok {
							break
						}
						candNil := nTable.nilnessOf(phi.Edges[edgeIdx])
						if candNil == unknown {
							// Do not save the nilness if it is unknown. There are two cases:
							// 1. the phi value cannot have nil as a valid value, e.g. it is an
							// int.
							// 2. the phi value can have nil as a valid value, but we do not know
							// the nilness of the value.
							continue
						}
						if !cloned {
							nTable = nTable.clone()
							cloned = true
						}
						nTable.expandNilness(phi, candNil)
					}
					// TODO: function call, field addr, store, etc.
				}
				staged = append(staged, nTable)
			}
		}

		// Commit staged tables into blocks[b.Index].
		var isUpdated bool
		bSet := &blocks[b.Index]
		for _, table := range staged {
			added := bSet.add(table)
			// A later duplicate must not hide an earlier new table.
			isUpdated = isUpdated || added
		}
		clear(staged)
		staged = staged[:0]

		// No need to visit the successors if the nilness table set of this block is not updated.
		if !isUpdated {
			continue
		}

		// Saved tables are never removed or modified. A counterexample at a return
		// therefore cannot be repaired by propagating more states through the graph.
		if blockHasContractCounterexample(b, param, bSet) {
			return nil
		}

		// TODO: nicely handle exponential explosion of tables.
		if bSet.len() >= _maxNumTablesPerBlock {
			// Too many tables, we should give up inferring contracts for this function.
			return nil
		}

		// Add successors to queue since the nilness table set of this block has been updated.
		queue = append(queue, b.Succs...)
	}

	return deriveContracts(retInstrs, fn, emptyTable, blocks)
}

type branchCond struct {
	eqSucc *ssa.BasicBlock
	neSucc *ssa.BasicBlock
	binOp  *ssa.BinOp
}

// evalBranch evaluates pred's branch condition toward succ under table.
// Returns (learnedVal, learnedNilness, reachable).
// When reachable == true and learnedVal == nil, the edge is reachable with no new fact
// (including when both operands are unknown); otherwise learnedNilness is isnonnil or isnil.
func evalBranch(succ *ssa.BasicBlock, cond branchCond, table nilnessTable) (ssa.Value, nilness, bool) {
	// TODO: for now we learn nilness from only these two condition: ? == ? and ? != ?
	if cond.binOp == nil || cond.eqSucc == nil || cond.neSucc == nil {
		// TODO: only binOp == nil is sufficient, but nilaway would not be happy with it.
		return nil, unknown, true
	}
	// TODO: each successor should learn a different nilness in terms of the variable
	//  involved in the condition.
	xnil := table.nilnessOf(cond.binOp.X)
	ynil := table.nilnessOf(cond.binOp.Y)

	// Both operands are known of nilness.
	// Determine whether the branch is reachable.
	if xnil != unknown && ynil != unknown {
		reachable := (xnil == ynil && succ == cond.eqSucc) || (xnil != ynil && succ == cond.neSucc)
		return nil, unknown, reachable
	}

	// Both operands are unknown. We don't need to record an explicit entry.
	if xnil == unknown && ynil == unknown {
		return nil, unknown, true
	}

	// Only one operand is known of nilness.
	if ynil == unknown {
		// learn the nilness of Y
		nn := xnil
		if succ != cond.eqSucc {
			nn = nn.negate()
		}
		return cond.binOp.Y, nn, true
	}
	// learn the nilness of X
	nn := ynil
	if succ != cond.eqSucc {
		nn = nn.negate()
	}
	return cond.binOp.X, nn, true
}

// deriveContracts checks nilness of parameter and return values at every exit block to infer
// contracts.
func deriveContracts(
	retInstrs []*ssa.Return,
	fn *ssa.Function,
	emptyTable nilnessTable,
	blocks []nilnessTableSet,
) Contracts {
	// TODO: verify other or multiple param/return contracts in the future; for now we consider
	//  contract(nonnil->nonnil) only.
	param := contractParam(fn)
	nonnilOrUnknownParamChoices := 0
	nilParamChoices := 0
	nonnilRetChoices := 0
	totalChoices := 0
	fallback := [1]nilnessTable{emptyTable}

	// We try to find a counterexample to nonnil->nonnil. If we find one, we immediately break out
	// of the loop and return the contract(nonnil->nonnil) does not hold. Otherwise, we will
	// move on to post-check before we can conclude the contaract(nonnil->nonnil) holds.
	for _, retInstr := range retInstrs {
		// b ends with a return
		ret := retInstr.Results[0]
		var tables []nilnessTable
		if blocks == nil {
			tables = fallback[:]
		} else {
			tables = blocks[retInstr.Block().Index].tables()
		}
		for _, table := range tables {
			totalChoices++
			pNil := table.nilnessOf(param)
			rNil := table.nilnessOf(ret)
			// All the possibilities:
			// nonnil->nonnil     // OK
			// unknown->nonnil    // OK
			// nil->nonnil        // OK
			// nonnil->unknown    // counterexample to contract(nonnil->nonnil)
			// unknown->unknown   // two cases
			//   unknown->unknown // counterexample in general
			//   x->x             // OK if two unknown are the same value
			// nil->unknown       // OK
			// nonnil->nil        // counterexample to contract(nonnil->nonnil)
			// unknown->nil       // counterexample to contract(nonnil->nonnil)
			// nil->nil           // OK
			//
			if rNil == isnonnil {
				nonnilRetChoices++
			}
			if pNil == isnil {
				nilParamChoices++
				// nil param never leads to a counterexample to contract(nonnil->nonnil)
				continue
			}
			// pNil == isnonnil or unknown, rNil can be anything, i.e. isnonnil, unknown, isnil.
			nonnilOrUnknownParamChoices++
			if isContractCounterexample(param, ret, pNil, rNil) {
				return nil
			}
		}
	}

	// Post-check: we deny contract(nonnil->nonnil) for the following cases:
	//
	// 1. If the parameter is nil at every path, the contract nonnil->nonnil is trivially true, but
	// we suppress inferring such a useless contract to avoid the following overhead, such as
	// trigger duplication. However, I feel it is not possible that all paths have the parameter as
	// isnil, since the parameter always starts with unknown, and we do only branching nil and
	// nonnil.
	//
	// 2. It is essentially _->nonnil that holds for this function, so it is not necessary to
	// infer nonnil->nonnil.
	if (nilParamChoices == totalChoices && nonnilOrUnknownParamChoices == 0) ||
		nonnilRetChoices == totalChoices {
		return nil
	}

	// totalChoices > nilParamChoices >= 0 && totalChoices >= nonnilOrUnknownParamChoices > 0 &&
	// nonnilRetChoices < totalChoices

	// nonnil->nonnil is valid at all exit blocks
	return Contracts{
		{Ins: []ContractVal{NonNil}, Outs: []ContractVal{NonNil}},
	}
}

// contractParam returns the SSA parameter that the single input of a contract refers to: the
// declared parameter if there is one, otherwise the receiver of a method without declared
// parameters (e.g., `func (m *T) Get() *T`).
//
// For methods with a declared parameter, fn.Params[0] is the receiver, while the contract (and its
// application at call sites, which uses the declared argument and parameter annotation sites) is
// about the declared parameter, so we skip the receiver there. Otherwise, fluent methods that
// return their receiver (e.g., `func (z *Int) Neg(x *Int) *Int { ...; return z }`) would
// incorrectly match the `isSameValue(param, ret)` rule via the receiver and be given a contract
// about `x`.
func contractParam(fn *ssa.Function) *ssa.Parameter {
	if fn.Signature.Params().Len() == 0 {
		// Only a method can reach here (see collectFunctionContracts), so fn.Params[0] is the
		// receiver.
		return fn.Params[0]
	}
	return fn.Params[len(fn.Params)-fn.Signature.Params().Len()]
}

// blockHasContractCounterexample reports whether a return block contains a state
// that rules out nonnil->nonnil.
func blockHasContractCounterexample(b *ssa.BasicBlock, param ssa.Value, tables *nilnessTableSet) bool {
	if len(b.Instrs) == 0 {
		return false
	}

	ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return)
	if !ok {
		return false
	}

	result := ret.Results[0]
	for _, table := range tables.tables() {
		paramNilness := table.nilnessOf(param)
		resultNilness := table.nilnessOf(result)
		if isContractCounterexample(param, result, paramNilness, resultNilness) {
			return true
		}
	}
	return false
}

// isContractCounterexample reports whether a state rules out nonnil->nonnil.
// Unknown nilness also prevents inference, except when the parameter itself is returned.
func isContractCounterexample(param, ret ssa.Value, pNil, rNil nilness) bool {
	return pNil != isnil && rNil != isnonnil &&
		!(pNil == unknown && rNil == unknown && isSameValue(param, ret))
}

// isSameValue reports whether ret is provably the same SSA value as param, including
// trivial phi nodes whose every incoming edge is param.
func isSameValue(param, ret ssa.Value) bool {
	if param == ret {
		return true
	}
	phi, ok := ret.(*ssa.Phi)
	if !ok || len(phi.Edges) == 0 {
		return false
	}
	for _, edge := range phi.Edges {
		if edge != param {
			return false
		}
	}
	return true
}

func getReturnInstrs(fn *ssa.Function) []*ssa.Return {
	returnInstrs := make([]*ssa.Return, 0)
	for _, b := range fn.Blocks {
		// len(x) still returns 0 when x is nil
		if len(b.Succs) != 0 || len(b.Instrs) == 0 {
			continue
		}
		// b is an exit block, either panic or return
		if instr, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok {
			returnInstrs = append(returnInstrs, instr)
		}
	}
	return returnInstrs
}

// decodeBranch reports whether b ends with an equality or inequality comparison whose operands
// can be nil, returning the equal successor, not-equal successor, and binary operation.
// Otherwise, it returns a zero branchCond.
func decodeBranch(b *ssa.BasicBlock) branchCond {
	if len(b.Instrs) == 0 {
		return branchCond{}
	}
	ifInstr, ok := b.Instrs[len(b.Instrs)-1].(*ssa.If)
	if !ok {
		return branchCond{}
	}
	binOp, ok := ifInstr.Cond.(*ssa.BinOp)
	// Check only one operand is sufficient since the two operands must have the same type.
	if !ok || typeshelper.TypeBarsNilness(binOp.X.Type()) {
		// not a binary comparison or the type cannot have nil as a value.
		return branchCond{}
	}
	switch binOp.Op {
	case token.EQL:
		return branchCond{eqSucc: b.Succs[0], neSucc: b.Succs[1], binOp: binOp}
	case token.NEQ:
		return branchCond{eqSucc: b.Succs[1], neSucc: b.Succs[0], binOp: binOp}
	}
	return branchCond{}
}
