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
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
)

// The decoder must get its input in large pieces: every read from a pipe is a
// round trip to the writer.
func TestCmdStreamDecoderReadsLargeInput(t *testing.T) {
	const size = 64 << 20
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), stdinReadsHelperEnv+"=1")
	// DecompressStream hands the decoder its bufferedReader.
	out, err := cmdStream(cmd, newBufferedReader(bytes.NewReader(make([]byte, size))))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	b, err := io.ReadAll(out)
	if err != nil {
		t.Fatal(err)
	}
	var total, reads int
	if _, err := fmt.Sscan(string(b), &total, &reads); err != nil {
		t.Fatalf("helper output %q: %v", b, err)
	}
	if total != size {
		t.Fatalf("decoder read %d bytes, want %d", total, size)
	}
	t.Logf("decoder read %d bytes in %d reads, %d bytes per read", total, reads, total/reads)
	if total/reads < 256<<10 {
		t.Fatalf("decoder read %d bytes per read, want at least %d", total/reads, 256<<10)
	}
}
