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
	"bytes"
	"io"
	"os"
	"os/exec"
	"strconv"
	"testing"
)

// A default Windows pipe returns at most 4 KiB per read, which caps igzip at a
// tenth of the rate it decodes a file at. The decoder must be able to read
// its input in large pieces.
func TestCmdStreamDecoderReadsLargeInput(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), stdinReadsHelperEnv+"=1")
	out, err := cmdStream(cmd, bytes.NewReader(make([]byte, 64<<20)))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	b, err := io.ReadAll(out)
	if err != nil {
		t.Fatal(err)
	}
	largest, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatalf("helper output %q: %v", b, err)
	}
	if largest < 256<<10 {
		t.Fatalf("largest decoder stdin read was %d bytes, want at least %d", largest, 256<<10)
	}
}
