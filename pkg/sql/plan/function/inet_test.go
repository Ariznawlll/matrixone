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
	"github.com/matrixorigin/matrixone/pkg/container/types"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestNetworkAddressBatches(t *testing.T) {
	p := newScalarTestProcess(t)
	in := inputColumn(types.T_varchar, []string{"127.0.0.1", "::ffff:127.0.0.1", "::1", "invalid", "fe80::1%en0", "1.1.1.1"}, 5)
	requireFunction(t, p, IsIPv4, wantColumn(types.T_int64, []int64{1, 1, 0, 0, 0, 0}, 5), in)
	requireFunction(t, p, IsIPv6, wantColumn(types.T_int64, []int64{0, 0, 1, 0, 0, 0}, 5), in)
	requireFunction(t, p, InetAton, wantColumn(types.T_uint64, []uint64{0x7f000001, 0x7f000001, 0, 0, 0, 0}, 2, 3, 4, 5), in)
	v4 := string([]byte{127, 0, 0, 1})
	v6 := string(make([]byte, 15)) + "\x01"
	mapped := string(make([]byte, 10)) + "\xff\xff" + v4
	compat := string(make([]byte, 12)) + v4
	requireFunction(t, p, Inet6Aton, wantColumn(types.T_varbinary, []string{v4, v4, v6, "", "", ""}, 3, 4, 5), in)
	binary := inputColumn(types.T_varbinary, []string{v4, mapped, compat, v6, "bad", string(make([]byte, 16)), ""}, 6)
	requireFunction(t, p, Inet6Ntoa, wantColumn(types.T_varchar, []string{"127.0.0.1", "127.0.0.1", "::7f00:1", "::1", "", "::", ""}, 4, 6), binary)
	requireFunction(t, p, IsIPv4Mapped, wantColumn(types.T_int64, []int64{0, 1, 0, 0, 0, 0, 0}, 6), binary)
	requireFunction(t, p, IsIPv4Compat, wantColumn(types.T_int64, []int64{0, 0, 1, 1, 0, 0, 0}, 6), binary)
	requireFunction(t, p, InetNtoa, wantColumn(types.T_varchar, []string{"255.255.255.255", "0.0.0.0"}), int64Col(-1, 1<<32))
}

func TestInet6ConstantAndMaskedLengths(t *testing.T) {
	p := newScalarTestProcess(t)
	for _, fn := range []fEvalFn{Inet6Aton, Inet6Ntoa} {
		for _, tc := range []struct {
			input     FunctionTestInput
			selection *FunctionSelectList
		}{
			{constValue(types.T_varchar, "bad"), nil},
			{constColumn(types.T_varchar, []string{""}, 0), nil},
			{varcharCol("bad", "bad", "bad"), &FunctionSelectList{AllNull: true}},
		} {
			fc := NewFunctionTestCase(p, []FunctionTestInput{tc.input}, wantColumn(types.T_varchar, make([]string, 3), 0, 1, 2), fn).WithSelectList(tc.selection)
			fc.fnLength = 3
			ok, msg := fc.RunAndFree()
			require.True(t, ok, msg)
		}
	}
}
