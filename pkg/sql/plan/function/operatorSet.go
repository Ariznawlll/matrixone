// Copyright 2021 - 2022 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package function

import (
	"math"
	"unicode/utf8"

	"github.com/matrixorigin/matrixone/pkg/common/moerr"
	"github.com/matrixorigin/matrixone/pkg/container/types"
	"github.com/matrixorigin/matrixone/pkg/container/vector"
	"github.com/matrixorigin/matrixone/pkg/vm/process"
	"golang.org/x/exp/constraints"
)

var (
	// operater `CASE` supported return type.
	retOperatorCaseSupports = []types.T{
		types.T_int8, types.T_int16, types.T_int32, types.T_int64,
		types.T_uint8, types.T_uint16, types.T_uint32, types.T_uint64,
		types.T_float32, types.T_float64,
		types.T_bool,
		types.T_bit,
		types.T_uuid,
		types.T_date, types.T_datetime, types.T_timestamp, types.T_time,
		types.T_decimal64, types.T_decimal128, types.T_decimal256,
		types.T_varchar, types.T_char, types.T_blob, types.T_text, types.T_json, types.T_datalink,
	}
)

func mixedStringNumericToVarchar(source []types.Type) (types.Type, bool) {
	hasString := false
	hasNumeric := false
	for _, t := range source {
		if t.Oid.IsMySQLString() {
			hasString = true
		}
		if t.Oid.IsInteger() || t.Oid.IsFloat() || t.Oid.IsDecimal() {
			hasNumeric = true
		}
		if hasString && hasNumeric {
			retType := types.T_varchar.ToType()
			retType.Width = types.MaxVarBinaryLen
			return retType, true
		}
	}
	return types.Type{}, false
}

func signedUnsignedIntegerCommonType(source []types.Type) (types.Type, bool) {
	hasSigned := false
	hasUnsigned := false
	maxWidth := int32(0)
	for _, typ := range source {
		switch typ.Oid {
		case types.T_any:
			// An untyped NULL branch affects result nullability, but it has no
			// numeric domain and must not change the common integer type.
			continue
		case types.T_int8, types.T_int16, types.T_int32, types.T_int64:
			hasSigned = true
		case types.T_uint8, types.T_uint16, types.T_uint32, types.T_uint64:
			hasUnsigned = true
		default:
			return types.Type{}, false
		}
		if width := integerIntegralWidth(typ.Oid); width > maxWidth {
			maxWidth = width
		}
	}
	if !hasSigned || !hasUnsigned {
		return types.Type{}, false
	}

	width := maxWidth + 1
	oid, ok := decimalTypeForRequiredWidth(types.T_decimal64, width)
	if !ok {
		return types.Type{}, false
	}
	return types.New(oid, width, 0), true
}

func binaryStringCommonType(source []types.Type) (types.Type, bool) {
	hasBinary := false
	sameFixedBinary := true
	hasFixedBinary := false
	fixedBinaryWidth := int32(0)
	width := int32(0)
	for _, typ := range source {
		switch typ.Oid {
		case types.T_any:
			// NULL has no concrete binary representation. It affects result
			// nullability, but must not change the common type of the value
			// branches.
			continue
		case types.T_binary:
			hasBinary = true
			if !hasFixedBinary {
				fixedBinaryWidth = typ.Width
				hasFixedBinary = true
			} else if typ.Width != fixedBinaryWidth {
				sameFixedBinary = false
			}
			if typ.Width > width {
				width = typ.Width
			}
		case types.T_varbinary:
			hasBinary = true
			sameFixedBinary = false
			if typ.Width > width {
				width = typ.Width
			}
		case types.T_char, types.T_varchar:
			sameFixedBinary = false
			// Character widths count runes, while VARBINARY widths count bytes.
			// Reserve the maximum utf8mb4 encoding size without exceeding the
			// largest representable VARBINARY width.
			byteWidth := int32(types.MaxVarBinaryLen)
			if typ.Width >= 0 && typ.Width <= int32(types.MaxVarBinaryLen/utf8.UTFMax) {
				byteWidth = typ.Width * utf8.UTFMax
			}
			if byteWidth > width {
				width = byteWidth
			}
		default:
			return types.Type{}, false
		}
	}
	if !hasBinary {
		return types.Type{}, false
	}
	if sameFixedBinary {
		return types.New(types.T_binary, fixedBinaryWidth, 0), true
	}
	return types.New(types.T_varbinary, width, 0), true
}

func needDecimalMetadataCast(source []types.Type, target types.Type) bool {
	if !target.Oid.IsDecimal() {
		return false
	}
	for i := range source {
		if source[i].Oid != target.Oid {
			return true
		}
		if source[i].Scale != target.Scale || source[i].Width != target.Width {
			return true
		}
	}
	return false
}

func requireDecimalReturn(source []types.Type) bool {
	hasDecimal := false
	for i := range source {
		if source[i].Oid.IsDecimal() {
			hasDecimal = true
			continue
		}
		if source[i].Oid == types.T_any || source[i].IsIntOrUint() {
			continue
		}
		return false
	}
	return hasDecimal
}

func textStringCommonType(source []types.Type) (types.Type, bool, bool) {
	hasText := false
	aligned := true
	for _, input := range source {
		switch input.Oid {
		case types.T_text:
			hasText = true
		case types.T_any, types.T_char, types.T_varchar:
			aligned = false
		case types.T_date, types.T_datetime, types.T_timestamp, types.T_time, types.T_year:
			// With a TEXT arm, preserve the selected string. Parsing it as a
			// temporal value can turn a non-NULL fallback into NULL.
			aligned = false
		default:
			return types.Type{}, false, false
		}
	}
	if !hasText {
		return types.Type{}, false, false
	}
	return types.T_text.ToType(), aligned, true
}

// caseCheck check `case X then Y case X1 then Y1 ... (else Z)`
func caseCheck(_ []overload, inputs []types.Type) checkResult {
	l := len(inputs)

	needCast := false
	if l >= 2 {
		// X should be bool or Int.
		for i := 0; i < l-1; i += 2 {
			if inputs[i].Oid != types.T_bool {
				if inputs[i].IsIntOrUint() {
					needCast = true
				} else {
					return newCheckResultWithFailure(failedFunctionParametersWrong)
				}
			}
		}

		// Result operands must share one physical type.
		minCost := math.MaxInt32
		retType := types.Type{}
		source := make([]types.Type, 0, (l+1)/2)
		for j := 1; j < l; j += 2 {
			source = append(source, inputs[j])
		}
		if l%2 == 1 {
			source = append(source, inputs[l-1])
		}
		allEnum := true
		for _, typ := range source {
			allEnum = allEnum && typ.Oid == types.T_enum
		}
		if allEnum {
			if !needCast {
				return newCheckResultWithSuccess(0)
			}
			finalTypes := append([]types.Type(nil), inputs...)
			for i := 0; i < l-1; i += 2 {
				finalTypes[i] = types.T_bool.ToType()
			}
			return newCheckResultWithCast(0, finalTypes)
		}

		if retType, ok := binaryStringCommonType(source); ok {
			finalTypes := make([]types.Type, len(inputs))
			for i := range finalTypes {
				if i%2 == 0 && !(len(inputs)%2 == 1 && i == len(inputs)-1) {
					finalTypes[i] = types.T_bool.ToType()
				} else {
					finalTypes[i] = retType
				}
			}
			return newCheckResultWithCast(0, finalTypes)
		}
		if retType, ok := mixedStringNumericToVarchar(source); ok {
			finalTypes := make([]types.Type, len(inputs))
			for i := range finalTypes {
				if i%2 == 0 {
					finalTypes[i] = types.T_bool.ToType()
				} else {
					finalTypes[i] = retType
				}
			}
			if len(inputs)%2 == 1 {
				finalTypes[len(finalTypes)-1] = retType
			}
			return newCheckResultWithCast(0, finalTypes)
		}
		if retType, ok := signedUnsignedIntegerCommonType(source); ok {
			finalTypes := make([]types.Type, len(inputs))
			for i := range finalTypes {
				if i%2 == 0 && !(len(inputs)%2 == 1 && i == len(inputs)-1) {
					finalTypes[i] = types.T_bool.ToType()
				} else {
					finalTypes[i] = retType
				}
			}
			return newCheckResultWithCast(0, finalTypes)
		}
		if retType, resultAligned, ok := textStringCommonType(source); ok {
			finalTypes := make([]types.Type, len(inputs))
			shouldCast := needCast || !resultAligned
			for i := range finalTypes {
				if i%2 == 0 && !(len(inputs)%2 == 1 && i == len(inputs)-1) {
					finalTypes[i] = types.T_bool.ToType()
				} else {
					finalTypes[i] = retType
				}
				if finalTypes[i].Oid != inputs[i].Oid {
					shouldCast = true
				}
			}
			if !shouldCast {
				return newCheckResultWithSuccess(0)
			}
			return newCheckResultWithCast(0, finalTypes)
		}

		target := make([]types.T, len(source))
		decimalReturnRequired := requireDecimalReturn(source)

		for _, rett := range retOperatorCaseSupports {
			if decimalReturnRequired && !rett.IsDecimal() {
				continue
			}
			for i := range target {
				target[i] = rett
			}
			c, cost := tryToMatch(source, target)
			if c == matchFailed {
				continue
			}
			if cost < minCost {
				candidate := rett.ToType()
				if candidate.Oid.IsDecimal() {
					if !setSafeDecimalWidthAndScaleFromSource(&candidate, source) {
						continue
					}
				} else if candidate.Oid.IsMySQLString() {
					setMaxWidthFromSource(&candidate, source)
				}
				retType, minCost = candidate, cost
			}
		}
		if minCost == math.MaxInt32 {
			return newCheckResultWithFailure(failedFunctionParametersWrong)
		}
		finalTypes := make([]types.Type, len(inputs))
		shouldCast := needCast || retType.Oid.IsMySQLString() || needDecimalMetadataCast(source, retType)
		for i := range finalTypes {
			if i%2 == 0 && !(len(inputs)%2 == 1 && i == len(inputs)-1) {
				finalTypes[i] = types.T_bool.ToType()
			} else {
				finalTypes[i] = retType
			}
			if finalTypes[i].Oid != inputs[i].Oid {
				shouldCast = true
			}
		}
		if !shouldCast {
			return newCheckResultWithSuccess(0)
		}

		return newCheckResultWithCast(0, finalTypes)
	}
	return newCheckResultWithFailure(failedFunctionParametersWrong)
}

func sqlUDFGuard(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	// The CASE executor has evaluated the total guard and the body on
	// the caller's selected rows. Preserve the exact physical type and
	// literal flag, including when successive executions change the flag.
	out := result.GetResultVector()
	out.SetLength(0)
	out.SetIsBin(parameters[1].GetIsBin())
	return out.UnionBatch(parameters[1], 0, length, nil, proc.Mp())
}

func caseFn(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return evalConditional(parameters, result, length, selectList, false, SQLCompatibilityMySQL)
}

var (
	retOperatorIffSupports = []types.T{
		types.T_int8, types.T_int16, types.T_int32, types.T_int64,
		types.T_uint8, types.T_uint16, types.T_uint32, types.T_uint64,
		types.T_float32, types.T_float64,
		types.T_uuid,
		types.T_bool, types.T_date, types.T_datetime,
		types.T_bit,
		types.T_varchar, types.T_char, types.T_blob, types.T_text, types.T_json,
		types.T_decimal64, types.T_decimal128, types.T_decimal256,
		types.T_timestamp, types.T_time, types.T_datalink,
		types.T_array_float32, types.T_array_float64,
		types.T_array_bf16, types.T_array_float16,
		types.T_array_int8, types.T_array_uint8,
	}
)

func iffCheck(_ []overload, inputs []types.Type) checkResult {
	// iff(x, y, z)
	if len(inputs) == 3 {
		conditionType := inputs[0]
		needCast := conditionType.Oid == types.T_any
		if needCast {
			conditionType = types.T_bool.ToType()
		} else if conditionType.Oid != types.T_bool &&
			!conditionType.IsNumeric() && !conditionType.Oid.IsMySQLString() {
			return newCheckResultWithFailure(failedFunctionParametersWrong)
		}

		source := []types.Type{inputs[1], inputs[2]}
		if source[0].Oid.IsArrayRelate() || source[1].Oid.IsArrayRelate() {
			vectorIdx := 0
			if !source[0].Oid.IsArrayRelate() {
				vectorIdx = 1
			}
			otherIdx := 1 - vectorIdx
			if !source[otherIdx].Oid.IsArrayRelate() &&
				source[otherIdx].Oid != types.T_any &&
				!source[otherIdx].Oid.IsMySQLString() {
				return newCheckResultWithFailure(failedFunctionParametersWrong)
			}
			retType := source[vectorIdx]
			if source[otherIdx].Oid.IsArrayRelate() {
				if source[0].Width != source[1].Width {
					return newCheckResultWithFailure(failedFunctionParametersWrong)
				}
				switch {
				case source[0].Oid == source[1].Oid:
					retType = source[0]
				case source[0].Oid == types.T_array_float32 && source[1].Oid == types.T_array_float64,
					source[0].Oid == types.T_array_float64 && source[1].Oid == types.T_array_float32:
					retType = types.New(types.T_array_float64, source[0].Width, 0)
				default:
					return newCheckResultWithFailure(failedFunctionParametersWrong)
				}
			}
			finalTypes := []types.Type{conditionType, retType, retType}
			if needCast || source[0] != retType || source[1] != retType {
				return newCheckResultWithCast(0, finalTypes)
			}
			return newCheckResultWithSuccess(0)
		}
		if source[0].Oid == types.T_binary || source[0].Oid == types.T_varbinary ||
			source[1].Oid == types.T_binary || source[1].Oid == types.T_varbinary {
			binaryIdx := 0
			if source[0].Oid == types.T_any {
				binaryIdx = 1
			}
			otherIdx := 1 - binaryIdx
			if source[otherIdx].Oid == types.T_any {
				retType := source[binaryIdx]
				setMaxWidthFromSource(&retType, source)
				finalTypes := []types.Type{conditionType, retType, retType}
				return newCheckResultWithCast(0, finalTypes)
			}
		}
		if retType, ok := binaryStringCommonType(source); ok {
			return newCheckResultWithCast(0, []types.Type{conditionType, retType, retType})
		}
		if retType, ok := mixedStringNumericToVarchar(source); ok {
			return newCheckResultWithCast(0, []types.Type{conditionType, retType, retType})
		}
		if retType, ok := signedUnsignedIntegerCommonType(source); ok {
			return newCheckResultWithCast(0, []types.Type{conditionType, retType, retType})
		}
		if retType, resultAligned, ok := textStringCommonType(source); ok {
			finalTypes := []types.Type{conditionType, retType, retType}
			shouldCast := needCast || !resultAligned
			for i := range inputs {
				if inputs[i].Oid != finalTypes[i].Oid {
					shouldCast = true
				}
			}
			if !shouldCast {
				return newCheckResultWithSuccess(0)
			}
			return newCheckResultWithCast(0, finalTypes)
		}

		minCost := math.MaxInt32
		retType := types.Type{}

		target := make([]types.T, 2)
		decimalReturnRequired := requireDecimalReturn(source)
		for _, rett := range retOperatorIffSupports {
			if decimalReturnRequired && !rett.IsDecimal() {
				continue
			}
			target[0], target[1] = rett, rett

			c, cost := tryToMatch(source, target)
			if c == matchFailed {
				continue
			}
			if cost < minCost {
				candidate := rett.ToType()
				if candidate.Oid.IsDecimal() {
					if !setSafeDecimalWidthAndScaleFromSource(&candidate, source) {
						continue
					}
				} else if candidate.Oid.IsMySQLString() {
					setMaxWidthFromSource(&candidate, source)
				}
				retType, minCost = candidate, cost
			}
		}

		if minCost == math.MaxInt32 {
			return newCheckResultWithFailure(failedFunctionParametersWrong)
		}
		finalTypes := []types.Type{conditionType, retType, retType}
		shouldCast := needCast || retType.Oid.IsMySQLString() || needDecimalMetadataCast(source, retType)
		for i := range inputs {
			if inputs[i].Oid != finalTypes[i].Oid {
				shouldCast = true
			}
		}
		if !shouldCast {
			return newCheckResultWithSuccess(0)
		}
		return newCheckResultWithCast(0, finalTypes)
	}
	return newCheckResultWithFailure(failedFunctionParametersWrong)
}

func IffConditionTruthyAt(vec *vector.Vector, row uint64, mode SQLCompatibilityMode) (bool, error) {
	if vec.IsConstNull() || vec.GetNulls().Contains(row) {
		return false, nil
	}

	switch vec.GetType().Oid {
	case types.T_bool:
		return vector.GetFixedAtNoTypeCheck[bool](vec, int(row)), nil
	case types.T_bit:
		return vector.GetFixedAtNoTypeCheck[uint64](vec, int(row)) != 0, nil
	case types.T_int8:
		return vector.GetFixedAtNoTypeCheck[int8](vec, int(row)) != 0, nil
	case types.T_int16:
		return vector.GetFixedAtNoTypeCheck[int16](vec, int(row)) != 0, nil
	case types.T_int32:
		return vector.GetFixedAtNoTypeCheck[int32](vec, int(row)) != 0, nil
	case types.T_int64:
		return vector.GetFixedAtNoTypeCheck[int64](vec, int(row)) != 0, nil
	case types.T_uint8:
		return vector.GetFixedAtNoTypeCheck[uint8](vec, int(row)) != 0, nil
	case types.T_uint16:
		return vector.GetFixedAtNoTypeCheck[uint16](vec, int(row)) != 0, nil
	case types.T_uint32:
		return vector.GetFixedAtNoTypeCheck[uint32](vec, int(row)) != 0, nil
	case types.T_uint64:
		return vector.GetFixedAtNoTypeCheck[uint64](vec, int(row)) != 0, nil
	case types.T_float32:
		return vector.GetFixedAtNoTypeCheck[float32](vec, int(row)) != 0, nil
	case types.T_float64:
		return vector.GetFixedAtNoTypeCheck[float64](vec, int(row)) != 0, nil
	case types.T_decimal64:
		return vector.GetFixedAtNoTypeCheck[types.Decimal64](vec, int(row)) != 0, nil
	case types.T_decimal128:
		return vector.GetFixedAtNoTypeCheck[types.Decimal128](vec, int(row)).Compare(types.Decimal128{}) != 0, nil
	case types.T_decimal256:
		return vector.GetFixedAtNoTypeCheck[types.Decimal256](vec, int(row)).Compare(types.Decimal256{}) != 0, nil
	case types.T_char, types.T_varchar, types.T_binary, types.T_varbinary, types.T_blob, types.T_text:
		value, err := parseBytesToFloat(vec.GetBytesAt(int(row)), vec.GetIsBin(), 64, mode)
		if err != nil {
			return false, err
		}
		return value != 0, nil
	default:
		return false, moerr.NewInvalidArgNoCtx("IF condition", vec.GetType().String())
	}
}

func iffFn(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return evalConditional(parameters, result, length, selectList, true, CompatibilityModeFromProcess(proc))
}

type conditionalBranches struct {
	args      []*vector.Vector
	selection *FunctionSelectList
	isIF      bool
	mode      SQLCompatibilityMode
}

type whenBranch[T types.FixedSizeT] struct {
	when vector.FunctionParameterWrapper[bool]
	then vector.FunctionParameterWrapper[T]
}

// Prepare typed accessors once. Values may need widening (DECIMAL64 to
// DECIMAL128), including constants, even when only one branch matches.
func prepareBranches[T types.FixedSizeT](b conditionalBranches, result vector.FunctionResultWrapper, get func(vector.FunctionResultWrapper, int, *vector.Vector) vector.FunctionParameterWrapper[T], storage []whenBranch[T]) ([]whenBranch[T], vector.FunctionParameterWrapper[T]) {
	result.UseOptFunctionParamFrame(len(b.args))
	for i := 0; i+1 < len(b.args); i += 2 {
		branch := whenBranch[T]{then: get(result, i+1, b.args[i+1])}
		if !b.isIF || b.args[i].GetType().Oid == types.T_bool {
			branch.when = vector.OptGetParamFromWrapper[bool](result, i, b.args[i])
		}
		storage = append(storage, branch)
	}
	if len(b.args)%2 == 0 {
		return storage, nil
	}
	last := len(b.args) - 1
	return storage, get(result, last, b.args[last])
}

// A NULL condition falls through. A matching NULL result ends the search.
func selectBranch[T types.FixedSizeT](b conditionalBranches, arms []whenBranch[T], fallback vector.FunctionParameterWrapper[T], row uint64) (vector.FunctionParameterWrapper[T], error) {
	if !b.selection.ShouldEvalAllRow() && b.selection.Contains(row) {
		return nil, nil
	}
	for i := range arms {
		arm := &arms[i]
		if arm.when == nil {
			ok, err := IffConditionTruthyAt(b.args[0], row, b.mode)
			if err != nil {
				return nil, err
			}
			if ok {
				return arm.then, nil
			}
		} else if ok, isNull := arm.when.GetValue(row); !isNull && ok {
			return arm.then, nil
		}
	}
	return fallback, nil
}

func evalConditional(parameters []*vector.Vector, result vector.FunctionResultWrapper, length int, selection *FunctionSelectList, isIF bool, mode SQLCompatibilityMode) error {
	branches := conditionalBranches{args: parameters, selection: selection, isIF: isIF, mode: mode}
	rett := result.GetResultVector().GetType()
	switch rett.Oid {
	case types.T_bit:
		return writeBranch[uint64](branches, result, length)
	case types.T_int8:
		return writeBranch[int8](branches, result, length)
	case types.T_int16:
		return writeBranch[int16](branches, result, length)
	case types.T_int32:
		return writeBranch[int32](branches, result, length)
	case types.T_int64:
		return writeBranch[int64](branches, result, length)
	case types.T_uint8:
		return writeBranch[uint8](branches, result, length)
	case types.T_uint16:
		return writeBranch[uint16](branches, result, length)
	case types.T_uint32:
		return writeBranch[uint32](branches, result, length)
	case types.T_uint64:
		return writeBranch[uint64](branches, result, length)
	case types.T_float32:
		return writeBranch[float32](branches, result, length)
	case types.T_float64:
		return writeBranch[float64](branches, result, length)
	case types.T_uuid:
		return writeBranch[types.Uuid](branches, result, length)
	case types.T_bool:
		return writeBranch[bool](branches, result, length)
	case types.T_date:
		return writeBranch[types.Date](branches, result, length)
	case types.T_datetime:
		return writeBranch[types.Datetime](branches, result, length)
	case types.T_decimal64:
		return writeBranch[types.Decimal64](branches, result, length)
	case types.T_decimal128:
		return writeBranch[types.Decimal128](branches, result, length)
	case types.T_decimal256:
		return writeBranch[types.Decimal256](branches, result, length)
	case types.T_time:
		return writeBranch[types.Time](branches, result, length)
	case types.T_timestamp:
		return writeBranch[types.Timestamp](branches, result, length)
	case types.T_enum:
		return writeBranch[types.Enum](branches, result, length)
	case types.T_char, types.T_varchar, types.T_binary, types.T_varbinary,
		types.T_blob, types.T_text, types.T_datalink, types.T_json,
		types.T_array_float32, types.T_array_float64,
		types.T_array_bf16, types.T_array_float16, types.T_array_int8, types.T_array_uint8:
		return writeBranchBytes(branches, result, length)
	}
	panic("unreached code")
}

// A single flat boolean predicate can be read without an accessor.
// Keep typed accessors for the result arms, which can be NULL or const.
func (b conditionalBranches) simpleCondition() []bool {
	v := b.args[0]
	if len(b.args) != 3 || v.GetType().Oid != types.T_bool || v.IsConst() || v.GetNulls().Any() || !b.selection.ShouldEvalAllRow() {
		return nil
	}
	return vector.MustFixedColWithTypeCheck[bool](v)
}

func writeBranch[T types.FixedSizeTExceptStrType](b conditionalBranches, result vector.FunctionResultWrapper, length int) error {
	rs := vector.MustFunctionResult[T](result)
	if b.selection.skipsBatch(length) {
		rs.SetNullResult(uint64(length))
		return nil
	}
	var local [4]whenBranch[T]
	arms, fallback := prepareBranches(b, result, vector.OptGetParamFromWrapper[T], local[:0])
	out := result.GetResultVector()
	values := vector.MustFixedColNoTypeCheck[T](out)
	if cond := b.simpleCondition(); cond != nil {
		then := arms[0].then
		for i, ok := range cond[:length] {
			src := fallback
			if ok {
				src = then
			}
			v, null := src.GetValue(uint64(i))
			if null {
				out.GetNulls().Add(uint64(i))
			}
			values[i] = v
		}
		return nil
	}
	for i := 0; i < length; i++ {
		src, err := selectBranch(b, arms, fallback, uint64(i))
		if err != nil {
			return err
		}
		if src == nil {
			out.GetNulls().Add(uint64(i))
			continue
		}
		v, null := src.GetValue(uint64(i))
		if null {
			out.GetNulls().Add(uint64(i))
		}
		values[i] = v
	}
	return nil
}

func writeBranchBytes(b conditionalBranches, result vector.FunctionResultWrapper, length int) error {
	out := vector.MustFunctionResult[types.Varlena](result)
	if b.selection.skipsBatch(length) {
		out.SetNullResult(uint64(length))
		return nil
	}
	var local [4]whenBranch[types.Varlena]
	arms, fallback := prepareBranches(b, result, vector.OptGetBytesParamFromWrapper, local[:0])
	if cond := b.simpleCondition(); cond != nil {
		then := arms[0].then
		for i, ok := range cond[:length] {
			src := fallback
			if ok {
				src = then
			}
			if err := out.AppendBytes(src.GetStrValue(uint64(i))); err != nil {
				return err
			}
		}
		return nil
	}
	for i := 0; i < length; i++ {
		src, err := selectBranch(b, arms, fallback, uint64(i))
		if err != nil {
			return err
		}
		var data []byte
		null := true
		if src != nil {
			data, null = src.GetStrValue(uint64(i))
		}
		if err := out.AppendBytes(data, null); err != nil {
			return err
		}
	}
	return nil
}

func operatorUnaryPlus[T constraints.Integer | constraints.Float | types.Decimal64 | types.Decimal128 | types.Decimal256](parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return opUnaryFixedToFixed(parameters, result, proc, length, func(v T) T { return v }, selectList)
}

func operatorUnaryMinus[T constraints.Signed | constraints.Float](parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return opUnaryFixedToFixed(parameters, result, proc, length, func(v T) T { return -v }, selectList)
}

func operatorUnaryMinusDecimal64(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return opUnaryFixedToFixed(parameters, result, proc, length, types.Decimal64.Minus, selectList)
}

func operatorUnaryMinusDecimal128(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return opUnaryFixedToFixed(parameters, result, proc, length, types.Decimal128.Minus, selectList)
}

func operatorUnaryMinusDecimal256(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return opUnaryFixedToFixed(parameters, result, proc, length, types.Decimal256.Minus, selectList)
}

func funcBitInversion[T constraints.Integer](x T) uint64 {
	if x > 0 {
		n := uint64(x)
		return ^n
	} else {
		return uint64(^x)
	}
}

func operatorUnaryTilde[T constraints.Integer](parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return opUnaryFixedToFixed(parameters, result, proc, length, funcBitInversion[T], selectList)
}

func operatorOpIs(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	if !parameters[1].IsConst() || parameters[1].IsConstNull() {
		return moerr.NewInternalError(proc.Ctx, "second parameter of IS must be TRUE or FALSE")
	}
	want := vector.GetFixedAtNoTypeCheck[bool](parameters[1], 0)
	return evalIs(parameters[0], result, length, selectList, want, false)
}

func operatorOpIsNot(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	if !parameters[1].IsConst() || parameters[1].IsConstNull() {
		return moerr.NewInternalError(proc.Ctx, "second parameter of IS NOT must be TRUE or FALSE")
	}
	want := vector.GetFixedAtNoTypeCheck[bool](parameters[1], 0)
	return evalIs(parameters[0], result, length, selectList, want, true)
}

func operatorOpIsNull(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return evalIsNull(parameters[0], result, length, selectList, false)
}

func operatorOpIsNotNull(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return evalIsNull(parameters[0], result, length, selectList, true)
}

func operatorIsTrue(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return evalIs(parameters[0], result, length, selectList, true, false)
}

func operatorIsFalse(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return evalIs(parameters[0], result, length, selectList, false, false)
}

func operatorIsNotFalse(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return evalIs(parameters[0], result, length, selectList, false, true)
}

func operatorIsNotTrue(parameters []*vector.Vector, result vector.FunctionResultWrapper, proc *process.Process, length int, selectList *FunctionSelectList) error {
	return evalIs(parameters[0], result, length, selectList, true, true)
}

func evalIs(v *vector.Vector, result vector.FunctionResultWrapper, length int, selection *FunctionSelectList, want, negate bool) error {
	if selection.skipsBatch(length) {
		vector.MustFunctionResult[bool](result).SetNullResult(uint64(length))
		return nil
	}
	out := result.GetResultVector()
	values := vector.MustFixedColNoTypeCheck[bool](out)
	result.UseOptFunctionParamFrame(1)
	in := vector.OptGetParamFromWrapper[bool](result, 0, v)
	for i := 0; i < length; i++ {
		x, null := in.GetValue(uint64(i))
		values[i] = (!null && x == want) != negate
	}
	markUnselected(out.GetNulls(), length, selection)
	return nil
}

func evalIsNull(v *vector.Vector, result vector.FunctionResultWrapper, length int, selection *FunctionSelectList, negate bool) error {
	if selection.skipsBatch(length) {
		vector.MustFunctionResult[bool](result).SetNullResult(uint64(length))
		return nil
	}
	out := result.GetResultVector()
	values := vector.MustFixedColNoTypeCheck[bool](out)
	if v.IsConst() || !v.GetNulls().Any() {
		value := v.IsConstNull() != negate
		for i := 0; i < length; i++ {
			values[i] = value
		}
	} else {
		for i := 0; i < length; i++ {
			values[i] = v.GetNulls().Contains(uint64(i)) != negate
		}
	}
	markUnselected(out.GetNulls(), length, selection)
	return nil
}
