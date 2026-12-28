// Copyright 2026 Matrix Origin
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

package plan

import (
	"context"
	"github.com/matrixorigin/matrixone/pkg/catalog"
	"github.com/matrixorigin/matrixone/pkg/container/types"
	pb "github.com/matrixorigin/matrixone/pkg/pb/plan"
	"github.com/matrixorigin/matrixone/pkg/sql/parsers/tree"
	"strings"
)

// A released index may contain raw text despite a COLLATE declaration.
// Only opt new single-column keys into the weight representation. Never
// reinterpret the stored bytes of an unmarked index on upgrade.
const unicodeCIIndexVersion = "utf8mb4_unicode_ci_v1"

const uca0900IndexVersion = "utf8mb4_0900_ai_ci_v1"

func uca0900Index(idx *IndexDef) bool {
	if idx == nil || !idx.Unique || len(idx.Parts) != 1 || !strings.Contains(idx.IndexAlgoParams, uca0900IndexVersion) {
		return false
	}
	params, err := catalog.IndexParamsStringToMap(idx.IndexAlgoParams)
	return err == nil && params["key_encoding"] == uca0900IndexVersion
}

func markUnicodeCIIndexes(stmt *tree.CreateTable, create *pb.CreateTable) error {
	fallback := enumCreateTableDefault(stmt.Options)
	for _, item := range stmt.Defs {
		col, ok := item.(*tree.ColumnTableDef)
		if !ok {
			continue
		}
		name := columnCollationAttribute(col.Attributes)
		if name == "" && strings.EqualFold(fallback.collation, "utf8mb4_0900_ai_ci") {
			name = "utf8mb4_0900_ai_ci"
			for _, attr := range col.Attributes {
				if _, ok := attr.(*tree.AttributeCharset); ok {
					name = ""
					break
				}
			}
		}
		version := unicodeCIIndexVersion
		if name == "utf8mb4_0900_ai_ci" && stmt.InheritedTableDefault == nil {
			version = uca0900IndexVersion
		} else if name != "utf8mb4_unicode_ci" {
			continue
		}
		for _, idx := range create.TableDef.Indexes {
			if !idx.Unique || len(idx.Parts) != 1 || idx.Parts[0] != col.Name.ColName() || idx.IndexAlgoParams != "" {
				continue
			}
			for _, hidden := range create.IndexTables {
				if hidden.Name != idx.IndexTableName || len(hidden.Cols) == 0 || types.T(hidden.Cols[0].Typ.Id) != types.T_varchar {
					continue
				}
				attrs, err := catalog.IndexParamsMapToJsonString(map[string]string{"key_encoding": version})
				if err != nil {
					return err
				}
				idx.IndexAlgoParams = attrs
				hidden.Cols[0].Typ = Type{Id: int32(types.T_varbinary), Width: types.MaxVarcharLen}
			}
		}
	}
	return nil
}
func unicodeCIIndex(idx *IndexDef) bool {
	if idx == nil || !idx.Unique || len(idx.Parts) != 1 || !strings.Contains(idx.IndexAlgoParams, unicodeCIIndexVersion) {
		return false
	}
	params, err := catalog.IndexParamsStringToMap(idx.IndexAlgoParams)
	return err == nil && params["key_encoding"] == unicodeCIIndexVersion
}

// Positive values select a legacy prefix transform (substring).
// unicodeCIWeightPart (-1) denotes a full-column Unicode CI weight key.
// Values <= binaryPrefixBytesV1Base (-3) encode a bytes_v1 prefix transform
// with length = -transform - 2. Negative encodings are local to the planner
// binder and are never persisted.
const (
	unicodeCIWeightPart     = -1
	uca0900WeightPart       = -2
	binaryPrefixBytesV1Base = -3
)

func encodeBinaryPrefixBytesV1Transform(length int) int {
	return -length - 2
}

func decodeIndexPrefixTransform(transform int) (length int, binaryBytesV1 bool) {
	if transform > 0 {
		return transform, false
	}
	if transform <= binaryPrefixBytesV1Base {
		return -transform - 2, true
	}
	return 0, false
}

func indexPartTransforms(idx *IndexDef) (map[string]int, error) {
	if uca0900Index(idx) {
		return map[string]int{idx.Parts[0]: uca0900WeightPart}, nil
	}
	if unicodeCIIndex(idx) {
		return map[string]int{idx.Parts[0]: unicodeCIWeightPart}, nil
	}
	prefixLengths, err := catalog.IndexPrefixLengthsFromParamsWithError(idx.IndexAlgoParams)
	if err != nil {
		return nil, err
	}
	if len(prefixLengths) == 0 {
		return prefixLengths, nil
	}
	bytesV1, err := catalog.HasBinaryPrefixBytesV1Encoding(idx.IndexAlgoParams)
	if err != nil {
		return nil, err
	}
	if !bytesV1 {
		return prefixLengths, nil
	}
	encoded := make(map[string]int, len(prefixLengths))
	for part, length := range prefixLengths {
		encoded[part] = encodeBinaryPrefixBytesV1Transform(length)
	}
	return encoded, nil
}
func unicodeWeight(ctx context.Context, arg *Expr) (*Expr, error) {
	return BindFuncExprImplByPlanExpr(ctx, "_unicode_ci_key", []*Expr{arg})
}
func (b *baseBinder) unicodeCIColumn(arg *Expr) bool {
	col := arg.GetCol()
	if col == nil || b.ctx == nil || b.builder == nil || b.builder.qry == nil {
		return false
	}
	binding := b.ctx.bindingByTag[col.RelPos]
	if binding == nil || binding.nodeId < 0 || int(binding.nodeId) >= len(b.builder.qry.Nodes) {
		return false
	}
	table := b.builder.qry.Nodes[binding.nodeId].TableDef
	if table == nil || col.ColPos < 0 || int(col.ColPos) >= len(table.Cols) {
		return false
	}
	for _, idx := range table.Indexes {
		if unicodeCIIndex(idx) && idx.Parts[0] == table.Cols[col.ColPos].Name {
			return true
		}
	}
	return false
}
