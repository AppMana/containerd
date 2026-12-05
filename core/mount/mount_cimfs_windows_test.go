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

package mount

import (
	"errors"
	"testing"

	"github.com/Microsoft/hcsshim/osversion"
)

func TestWritableCimFSSupported(t *testing.T) {
	for _, build := range []uint16{osversion.LTSC2022, osversion.V25H1Server - 1} {
		if err := writableCimFSSupported(build); err != nil {
			t.Errorf("build %d: %v", build, err)
		}
	}
	for _, build := range []uint16{osversion.V25H1Server, osversion.LTSC2025, 26200} {
		if err := writableCimFSSupported(build); !errors.Is(err, ErrWritableCimFSUnsupported) {
			t.Errorf("build %d: got %v, want ErrWritableCimFSUnsupported", build, err)
		}
	}
}
