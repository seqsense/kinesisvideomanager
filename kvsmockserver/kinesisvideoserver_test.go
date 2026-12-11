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
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/at-wat/ebml-go"
	"github.com/google/go-cmp/cmp"

	kvm "github.com/seqsense/kinesisvideomanager/v2"
)

var (
	testTrackA  = kvm.TrackEntry{TrackNumber: 1, CodecID: "V_MPEG4/ISO/AVC"}
	testTrackB  = kvm.TrackEntry{TrackNumber: 1, CodecID: "V_AV1"}
	testTracksA = kvm.Tracks{TrackEntry: []kvm.TrackEntry{testTrackA}}
	testTracksB = kvm.Tracks{TrackEntry: []kvm.TrackEntry{testTrackB}}
)

func testBlock(timecode int16, data byte) ebml.Block {
	return ebml.Block{
		TrackNumber: 1,
		Timecode:    timecode,
		Data:        [][]byte{{data}},
	}
}

// --- minimal EBML walker for structural assertions ---

type walkedElem struct {
	name        string
	str         string // value of string leaves of interest
	unknownSize bool
}

var walkNames = map[uint64]string{
	0x1A45DFA3: "EBML",
	0x18538067: "Segment",
	0x1549A966: "Info",
	0x1654AE6B: "Tracks",
	0xAE:       "TrackEntry",
	0x86:       "CodecID",
	0x1F43B675: "Cluster",
	0xE7:       "Timecode",
	0xA3:       "SimpleBlock",
	0x1254C367: "Tags",
	0x7373:     "Tag",
	0x67C8:     "SimpleTag",
	0x45A3:     "TagName",
	0x4487:     "TagString",
}

// descend into these; everything else is skipped by its size
var walkContainers = map[uint64]bool{
	0x18538067: true, // Segment
	0x1654AE6B: true, // Tracks
	0xAE:       true, // TrackEntry
	0x1F43B675: true, // Cluster
	0x1254C367: true, // Tags
	0x7373:     true, // Tag
	0x67C8:     true, // SimpleTag
}

var walkStringLeaves = map[uint64]bool{
	0x86:   true, // CodecID
	0x45A3: true, // TagName
	0x4487: true, // TagString
}

func readVintID(b []byte) (uint64, int) {
	if len(b) == 0 {
		return 0, 0
	}
	n := 0
	for i := 0; i < 4; i++ {
		if b[0]&(0x80>>i) != 0 {
			n = i + 1
			break
		}
	}
	if n == 0 || len(b) < n {
		return 0, 0
	}
	v := uint64(0)
	for i := 0; i < n; i++ {
		v = v<<8 | uint64(b[i])
	}
	return v, n
}

func readVintSize(b []byte) (uint64, bool, int) {
	if len(b) == 0 {
		return 0, false, 0
	}
	n := 0
	var mask byte
	for i := 0; i < 8; i++ {
		if b[0]&(0x80>>i) != 0 {
			n = i + 1
			mask = 0x80 >> i
			break
		}
	}
	if n == 0 || len(b) < n {
		return 0, false, 0
	}
	v := uint64(b[0] &^ mask)
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[i])
	}
	if v == (uint64(1)<<(7*n))-1 {
		return v, true, n
	}
	return v, false, n
}

// walkEBML flattens the payload into a sequence of known elements. Container
// elements of interest are descended into; others are skipped by size.
func walkEBML(t *testing.T, b []byte) []walkedElem {
	t.Helper()
	var ret []walkedElem
	pos := 0
	for pos < len(b) {
		id, n := readVintID(b[pos:])
		if n == 0 {
			t.Fatalf("cannot parse element ID at %d", pos)
		}
		pos += n
		size, unknown, n := readVintSize(b[pos:])
		if n == 0 {
			t.Fatalf("cannot parse element size at %d", pos)
		}
		pos += n
		name, known := walkNames[id]
		if !known {
			name = fmt.Sprintf("0x%X", id)
		}
		e := walkedElem{name: name, unknownSize: unknown}
		switch {
		case walkContainers[id]:
			// continue into the children
		case walkStringLeaves[id]:
			e.str = string(b[pos : pos+int(size)])
			pos += int(size)
		default:
			if unknown {
				// descend into unknown-size elements to keep advancing
				continue
			}
			pos += int(size)
		}
		ret = append(ret, e)
	}
	return ret
}

// splitDocs splits the walked sequence into MKV documents at the EBML headers.
func splitDocs(elems []walkedElem) [][]walkedElem {
	var docs [][]walkedElem
	for _, e := range elems {
		if e.name == "EBML" {
			docs = append(docs, nil)
		}
		if len(docs) == 0 {
			docs = append(docs, nil)
		}
		docs[len(docs)-1] = append(docs[len(docs)-1], e)
	}
	return docs
}

func names(elems []walkedElem) []string {
	var ret []string
	for _, e := range elems {
		ret = append(ret, e.name)
	}
	return ret
}

func indexOf(elems []walkedElem, name string, from int) int {
	for i := from; i < len(elems); i++ {
		if elems[i].name == name {
			return i
		}
	}
	return -1
}

// --- helpers ---

func fetchFragmentList(t *testing.T, s *KinesisVideoServer, fragments []string) (int, []byte) {
	t.Helper()
	body := &bytes.Buffer{}
	fmt.Fprint(body, `{"Fragments":[`)
	for i, f := range fragments {
		if i > 0 {
			fmt.Fprint(body, ",")
		}
		fmt.Fprintf(body, "%q", f)
	}
	fmt.Fprint(body, `],"StreamName":"test-stream"}`)
	resp, err := http.Post(s.URL+"/getMediaForFragmentList", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, payload
}

func putMediaSegment(t *testing.T, s *KinesisVideoServer, seg segment) {
	t.Helper()
	buf := &bytes.Buffer{}
	if err := ebml.Marshal(&struct {
		Header  kvm.EBMLHeader `ebml:"EBML"`
		Segment segment        `ebml:",size=unknown"`
	}{Segment: seg}, buf); err != nil {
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
}

func registerTestFragments(s *KinesisVideoServer) (id1, id2 string) {
	s.RegisterFragment(FragmentTest{
		Cluster: ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
		Tags:    TagsTest{Tag: []kvm.Tag{{SimpleTag: []kvm.SimpleTag{{TagName: "TAG_X", TagString: "v1"}}}}},
		Tracks:  testTracksA,
	})
	s.RegisterFragment(FragmentTest{
		Cluster: ClusterTest{Timecode: 2000, SimpleBlock: []ebml.Block{testBlock(0, 0xbb)}},
		Tracks:  testTracksB,
	})
	return FragmentNumberFromTimecode(1000), FragmentNumberFromTimecode(2000)
}

// --- FragmentTest.Tracks ---

func TestFragmentTestTracks(t *testing.T) {
	t.Run("RegisterFragment and GetFragment keep Tracks", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		s.RegisterFragment(FragmentTest{
			Cluster: ClusterTest{Timecode: 1000},
			Tracks:  testTracksA,
		})
		f, ok := s.GetFragment(1000)
		if !ok {
			t.Fatal("fragment not found")
		}
		if diff := cmp.Diff(testTracksA, f.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks: %s", diff)
		}
	})

	t.Run("putMediaHook sees the received Tracks", func(t *testing.T) {
		var got kvm.Tracks
		s := NewKinesisVideoServer(WithPutMediaHook(func(tc uint64, f *FragmentTest, w http.ResponseWriter) bool {
			got = f.Tracks
			return true
		}))
		defer s.Close()
		putMediaSegment(t, s, segment{
			Tracks:  testTracksA,
			Cluster: ClusterTest{Timecode: 5000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
		})
		if diff := cmp.Diff(testTracksA, got); diff != "" {
			t.Fatalf("unexpected Tracks in hook: %s", diff)
		}
	})

	t.Run("putMedia stores the received Tracks", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		putMediaSegment(t, s, segment{
			Tracks:  testTracksA,
			Cluster: ClusterTest{Timecode: 5000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
		})
		f, ok := s.GetFragment(5000)
		if !ok {
			t.Fatal("fragment not found")
		}
		if diff := cmp.Diff(testTracksA, f.Tracks); diff != "" {
			t.Fatalf("unexpected stored Tracks: %s", diff)
		}
	})

	t.Run("putMediaHook rewrite of Tracks is stored", func(t *testing.T) {
		s := NewKinesisVideoServer(WithPutMediaHook(func(tc uint64, f *FragmentTest, w http.ResponseWriter) bool {
			f.Tracks = testTracksB
			return true
		}))
		defer s.Close()
		putMediaSegment(t, s, segment{
			Tracks:  testTracksA,
			Cluster: ClusterTest{Timecode: 5000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
		})
		f, ok := s.GetFragment(5000)
		if !ok {
			t.Fatal("fragment not found")
		}
		if diff := cmp.Diff(testTracksB, f.Tracks); diff != "" {
			t.Fatalf("unexpected stored Tracks: %s", diff)
		}
	})
}

// --- response format ---

func TestGetMediaForFragmentListFormat(t *testing.T) {
	t.Run("per-fragment documents in request order", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		id1, id2 := registerTestFragments(s)
		status, payload := fetchFragmentList(t, s, []string{id2, id1})
		if status != http.StatusOK {
			t.Fatalf("unexpected status: %d", status)
		}
		docs := splitDocs(walkEBML(t, payload))
		if len(docs) != 2 {
			t.Fatalf("expected 2 documents, got %d: %v", len(docs), names(walkEBML(t, payload)))
		}

		checkDoc := func(doc []walkedElem, wantID, wantCodec string, wantCustom map[string]string) {
			t.Helper()
			// element order: EBML -> Segment -> Info -> Tracks -> Tags -> Cluster -> Tags
			iSegment := indexOf(doc, "Segment", 0)
			iInfo := indexOf(doc, "Info", iSegment)
			iTracks := indexOf(doc, "Tracks", iInfo)
			iTags := indexOf(doc, "Tags", iTracks)
			iCluster := indexOf(doc, "Cluster", iTags)
			iTags2 := indexOf(doc, "Tags", iCluster)
			if iSegment < 0 || iInfo < 0 || iTracks < 0 || iTags < 0 || iCluster < 0 || iTags2 < 0 {
				t.Fatalf("unexpected element order: %v", names(doc))
			}
			// first SimpleTag of the pre-Cluster Tags is the fragment number
			iTagName := indexOf(doc, "TagName", iTags)
			if iTagName < 0 || iTagName > iCluster || doc[iTagName].str != kvm.TagNameFragmentNumber {
				t.Fatalf("expected %s as the first tag, got %v", kvm.TagNameFragmentNumber, names(doc))
			}
			if doc[iTagName+1].name != "TagString" || doc[iTagName+1].str != wantID {
				t.Fatalf("expected fragment number %s, got %+v", wantID, doc[iTagName+1])
			}
			iCodec := indexOf(doc, "CodecID", iTracks)
			if iCodec < 0 || iCodec > iTags || doc[iCodec].str != wantCodec {
				t.Fatalf("expected codec %s in Tracks, got %v", wantCodec, names(doc))
			}
			// custom tags after the Cluster
			got := map[string]string{}
			for i := iTags2; i < len(doc); i++ {
				if doc[i].name == "TagName" && i+1 < len(doc) && doc[i+1].name == "TagString" {
					got[doc[i].str] = doc[i+1].str
				}
			}
			if diff := cmp.Diff(wantCustom, got); diff != "" {
				t.Fatalf("unexpected custom tags: %s", diff)
			}
		}
		// request order: id2 first
		checkDoc(docs[0], id2, "V_AV1", map[string]string{})
		checkDoc(docs[1], id1, "V_MPEG4/ISO/AVC", map[string]string{"TAG_X": "v1"})
	})

	t.Run("single fragment yields a single document", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		id1, _ := registerTestFragments(s)
		status, payload := fetchFragmentList(t, s, []string{id1})
		if status != http.StatusOK {
			t.Fatalf("unexpected status: %d", status)
		}
		if docs := splitDocs(walkEBML(t, payload)); len(docs) != 1 {
			t.Fatalf("expected 1 document, got %d", len(docs))
		}
	})

	t.Run("duplicated fragment numbers are repeated in order", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		id1, _ := registerTestFragments(s)
		status, payload := fetchFragmentList(t, s, []string{id1, id1})
		if status != http.StatusOK {
			t.Fatalf("unexpected status: %d", status)
		}
		docs := splitDocs(walkEBML(t, payload))
		if len(docs) != 2 {
			t.Fatalf("expected 2 documents, got %d", len(docs))
		}
		for _, doc := range docs {
			i := indexOf(doc, "TagString", 0)
			if i < 0 || doc[i].str != id1 {
				t.Fatalf("expected both documents for %s", id1)
			}
		}
	})

	t.Run("AWS tags contain only the fragment number", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		id1, _ := registerTestFragments(s)
		_, payload := fetchFragmentList(t, s, []string{id1})
		doc := splitDocs(walkEBML(t, payload))[0]
		iTags := indexOf(doc, "Tags", 0)
		iCluster := indexOf(doc, "Cluster", 0)
		var tagNames []string
		for i := iTags; i < iCluster; i++ {
			if doc[i].name == "TagName" {
				tagNames = append(tagNames, doc[i].str)
			}
		}
		if diff := cmp.Diff([]string{kvm.TagNameFragmentNumber}, tagNames); diff != "" {
			t.Fatalf("unexpected tag names before the Cluster: %s", diff)
		}
	})

	t.Run("empty Tags element follows the Cluster without custom tags", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		_, id2 := registerTestFragments(s) // id2 has no custom tags
		_, payload := fetchFragmentList(t, s, []string{id2})
		doc := splitDocs(walkEBML(t, payload))[0]
		iCluster := indexOf(doc, "Cluster", 0)
		iTags2 := indexOf(doc, "Tags", iCluster)
		if iTags2 < 0 {
			t.Fatalf("expected a Tags element after the Cluster, got %v", names(doc))
		}
		for i := iTags2 + 1; i < len(doc); i++ {
			if doc[i].name == "Tag" || doc[i].name == "TagName" {
				t.Fatalf("expected the trailing Tags to be empty, got %v", names(doc[iTags2:]))
			}
		}
	})

	t.Run("no leading document unrelated to fragments", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		id1, id2 := registerTestFragments(s)
		_, payload := fetchFragmentList(t, s, []string{id1, id2})
		elems := walkEBML(t, payload)
		nEBML := 0
		for _, e := range elems {
			if e.name == "EBML" {
				nEBML++
			}
		}
		if nEBML != 2 {
			t.Fatalf("expected 2 EBML headers (one per fragment), got %d", nEBML)
		}
		// the first document carries the first requested fragment's number tag
		// before any Cluster
		doc := splitDocs(elems)[0]
		iTagString := indexOf(doc, "TagString", 0)
		iCluster := indexOf(doc, "Cluster", 0)
		if iTagString < 0 || (iCluster >= 0 && iCluster < iTagString) || doc[iTagString].str != id1 {
			t.Fatalf("expected the first document to carry fragment %s before its Cluster", id1)
		}
	})

	t.Run("zero-value Tracks yields an empty Tracks element", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		s.RegisterFragment(FragmentTest{
			Cluster: ClusterTest{Timecode: 3000, SimpleBlock: []ebml.Block{testBlock(0, 0xcc)}},
		})
		_, payload := fetchFragmentList(t, s, []string{FragmentNumberFromTimecode(3000)})
		doc := splitDocs(walkEBML(t, payload))[0]
		iTracks := indexOf(doc, "Tracks", 0)
		iTags := indexOf(doc, "Tags", 0)
		if iTracks < 0 || iTags < iTracks {
			t.Fatalf("expected a Tracks element before Tags, got %v", names(doc))
		}
		for i := iTracks + 1; i < iTags; i++ {
			if doc[i].name == "TrackEntry" {
				t.Fatalf("expected no TrackEntry in the empty Tracks, got %v", names(doc))
			}
		}
	})

	t.Run("explicitly empty Tracks is not distinguished", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		s.RegisterFragment(FragmentTest{
			Cluster: ClusterTest{Timecode: 3000, SimpleBlock: []ebml.Block{testBlock(0, 0xcc)}},
		})
		s.RegisterFragment(FragmentTest{
			Cluster: ClusterTest{Timecode: 4000, SimpleBlock: []ebml.Block{testBlock(0, 0xcc)}},
			Tracks:  kvm.Tracks{TrackEntry: []kvm.TrackEntry{}},
		})
		_, p1 := fetchFragmentList(t, s, []string{FragmentNumberFromTimecode(3000)})
		_, p2 := fetchFragmentList(t, s, []string{FragmentNumberFromTimecode(4000)})
		n1 := names(walkEBML(t, p1))
		n2 := names(walkEBML(t, p2))
		if diff := cmp.Diff(n1, n2); diff != "" {
			t.Fatalf("expected the same element structure: %s", diff)
		}
	})

	t.Run("Segment elements are unknown-size", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		id1, id2 := registerTestFragments(s)
		_, payload := fetchFragmentList(t, s, []string{id1, id2})
		nSegment := 0
		for _, e := range walkEBML(t, payload) {
			if e.name == "Segment" {
				nSegment++
				if !e.unknownSize {
					t.Fatal("expected unknown-size Segment")
				}
			}
		}
		if nSegment != 2 {
			t.Fatalf("expected 2 Segments, got %d", nSegment)
		}
	})

	t.Run("EBML header and Info are zero-value elements", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		id1, id2 := registerTestFragments(s)
		_, payload := fetchFragmentList(t, s, []string{id1, id2})

		expectedHeader := &bytes.Buffer{}
		if err := ebml.Marshal(&struct {
			Header kvm.EBMLHeader `ebml:"EBML"`
		}{}, expectedHeader); err != nil {
			t.Fatal(err)
		}
		expectedInfo := &bytes.Buffer{}
		if err := ebml.Marshal(&struct {
			Info kvm.Info
		}{}, expectedInfo); err != nil {
			t.Fatal(err)
		}
		if n := bytes.Count(payload, expectedHeader.Bytes()); n != 2 {
			t.Fatalf("expected 2 zero-value EBML headers, got %d", n)
		}
		if n := bytes.Count(payload, expectedInfo.Bytes()); n != 2 {
			t.Fatalf("expected 2 zero-value Info elements, got %d", n)
		}
	})
}

// --- request validation ---

func TestGetMediaForFragmentListValidation(t *testing.T) {
	t.Run("unknown fragment number returns 400", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		registerTestFragments(s)
		status, _ := fetchFragmentList(t, s, []string{"999"})
		if status != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", status)
		}
	})

	t.Run("mixed known and unknown fragment numbers return 400", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		id1, _ := registerTestFragments(s)
		status, _ := fetchFragmentList(t, s, []string{id1, "999"})
		if status != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", status)
		}
	})

	t.Run("empty fragment list returns 400", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		registerTestFragments(s)
		status, _ := fetchFragmentList(t, s, nil)
		if status != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", status)
		}
	})
}

func fetchGetMedia(t *testing.T, s *KinesisVideoServer) []walkedElem {
	t.Helper()
	resp, err := http.Post(s.URL+"/getMedia", "application/json",
		bytes.NewBufferString(`{"StartSelector":{"StartSelectorType":"PRODUCER_TIMESTAMP","StartTimestamp":0}}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return walkEBML(t, payload)
}

func codecIDsOf(doc []walkedElem) []string {
	var ret []string
	for _, e := range doc {
		if e.name == "CodecID" {
			ret = append(ret, e.str)
		}
	}
	return ret
}

// getMedia also serves the stored Tracks
func TestGetMediaServesTracks(t *testing.T) {
	t.Run("registered Tracks appear in the getMedia payload", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		s.RegisterFragment(FragmentTest{
			Cluster: ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
			Tracks:  testTracksA,
		})
		doc := fetchGetMedia(t, s)
		iTracks := indexOf(doc, "Tracks", 0)
		iCodec := indexOf(doc, "CodecID", iTracks)
		if iTracks < 0 || iCodec < 0 || doc[iCodec].str != "V_MPEG4/ISO/AVC" {
			t.Fatalf("expected getMedia to serve the stored Tracks, got %v", names(doc))
		}
	})

	t.Run("Tracks stored via putMedia appear in the getMedia payload", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		putMediaSegment(t, s, segment{
			Tracks:  testTracksB,
			Cluster: ClusterTest{Timecode: 5000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
		})
		doc := fetchGetMedia(t, s)
		iTracks := indexOf(doc, "Tracks", 0)
		iCodec := indexOf(doc, "CodecID", iTracks)
		if iTracks < 0 || iCodec < 0 || doc[iCodec].str != "V_AV1" {
			t.Fatalf("expected getMedia to serve the Tracks stored via putMedia, got %v", names(doc))
		}
	})

	t.Run("getMedia and getMediaForFragmentList serve the same Tracks", func(t *testing.T) {
		s := NewKinesisVideoServer()
		defer s.Close()
		s.RegisterFragment(FragmentTest{
			Cluster: ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
			Tracks:  testTracksA,
		})
		getMediaCodecs := codecIDsOf(fetchGetMedia(t, s))
		_, payload := fetchFragmentList(t, s, []string{FragmentNumberFromTimecode(1000)})
		listCodecs := codecIDsOf(walkEBML(t, payload))
		if diff := cmp.Diff(getMediaCodecs, listCodecs); diff != "" {
			t.Fatalf("expected the same Tracks from both endpoints: %s", diff)
		}
	})
}

// A fragment registered without Tracks yields an empty Tracks element from
// getMedia, same as before this change.
func TestGetMediaZeroValueTracks(t *testing.T) {
	s := NewKinesisVideoServer()
	defer s.Close()
	s.RegisterFragment(FragmentTest{
		Cluster: ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
	})
	doc := fetchGetMedia(t, s)
	iTracks := indexOf(doc, "Tracks", 0)
	if iTracks < 0 {
		t.Fatalf("expected an empty Tracks element, got %v", names(doc))
	}
	if iCodec := indexOf(doc, "CodecID", iTracks); iCodec >= 0 {
		t.Fatalf("expected no TrackEntry for a zero-value fragment, got %v", names(doc))
	}
}
