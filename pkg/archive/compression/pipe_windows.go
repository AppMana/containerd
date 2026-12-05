/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package compression

import (
	"os"
	"syscall"
)

// newCmdPipe returns a pipe whose buffer holds a whole chunk, so a chunk write
// completes without waiting for the other side to read it.
func newCmdPipe() (r, w *os.File, err error) {
	var p [2]syscall.Handle
	if err := syscall.CreatePipe(&p[0], &p[1], nil, cmdStreamChunkSize); err != nil {
		return nil, nil, os.NewSyscallError("CreatePipe", err)
	}
	return os.NewFile(uintptr(p[0]), "|0"), os.NewFile(uintptr(p[1]), "|1"), nil
}
