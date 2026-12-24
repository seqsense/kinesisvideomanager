// Copyright 2026 SEQSENSE, Inc.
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

package kvsmockserver

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	"github.com/at-wat/ebml-go"
	"github.com/google/go-cmp/cmp"

	kvm "github.com/seqsense/kinesisvideomanager/v2"
)

func TestPutMediaStoresTracks(t *testing.T) {
	s := NewKinesisVideoServer()
	defer s.Close()

	tracks := kvm.Tracks{TrackEntry: []kvm.TrackEntry{{TrackNumber: 1, CodecID: "V_AV1"}}}
	buf := &bytes.Buffer{}
	if err := ebml.Marshal(&struct {
		Header  kvm.EBMLHeader `ebml:"EBML"`
		Segment segment        `ebml:",size=unknown"`
	}{Segment: segment{
		Tracks: tracks,
		Cluster: ClusterTest{
			Timecode:    5000,
			SimpleBlock: []ebml.Block{{TrackNumber: 1, Data: [][]byte{{0xaa}}}},
		},
	}}, buf); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(s.URL+"/putMedia", "application/octet-stream", buf)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("putMedia failed: %d %s", resp.StatusCode, b)
	}

	f, ok := s.GetFragment(5000)
	if !ok {
		t.Fatal("fragment not found")
	}
	if diff := cmp.Diff(tracks, f.Tracks); diff != "" {
		t.Errorf("Unexpected stored Tracks: %s", diff)
	}
}
