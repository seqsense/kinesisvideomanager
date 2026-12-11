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

package mediafragment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/at-wat/ebml-go"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/go-cmp/cmp"

	kvm "github.com/seqsense/kinesisvideomanager/v2"
	kvsm "github.com/seqsense/kinesisvideomanager/v2/kvsmockserver"
)

// The behavior of the other endpoints (getDataEndpoint, putMedia response,
// listFragments) is verified by the existing tests of those endpoints
// passing unchanged.

var (
	trackEntryA = kvm.TrackEntry{TrackNumber: 1, CodecID: "V_MPEG4/ISO/AVC"}
	trackEntryB = kvm.TrackEntry{TrackNumber: 1, CodecID: "V_AV1"}
	tracksA     = kvm.Tracks{TrackEntry: []kvm.TrackEntry{trackEntryA}}
	tracksB     = kvm.Tracks{TrackEntry: []kvm.TrackEntry{trackEntryB}}
)

func testBlock(timecode int16, data byte) ebml.Block {
	return ebml.Block{
		TrackNumber: 1,
		Timecode:    timecode,
		Data:        [][]byte{{data}},
	}
}

func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cfg := aws.Config{
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", "token"),
		Region:       "ap-northeast-1",
		BaseEndpoint: &baseURL,
	}
	cli, err := New(ctx, kvm.StreamName("test-stream"), cfg)
	if err != nil {
		t.Fatalf("Failed to create new client: %v", err)
	}
	return cli
}

type gotFragment struct {
	meta   *kvm.FragmentMetadata
	blocks kvm.Fragment
}

// fetchAll runs GetMediaForFragmentList and collects the fragments and the
// errors notified to errHandler. A nil or io.ErrUnexpectedEOF return value
// is treated as success (https://github.com/at-wat/ebml-go/issues/193).
func fetchAll(t *testing.T, cli *Client, ids FragmentIDs) ([]gotFragment, []error) {
	t.Helper()
	frags, errs, err := fetchAllErr(t, cli, ids)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("GetMediaForFragmentList failed: %v", err)
	}
	return frags, errs
}

func fetchAllErr(t *testing.T, cli *Client, ids FragmentIDs) ([]gotFragment, []error, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var frags []gotFragment
	var errs []error
	err := cli.GetMediaForFragmentList(ctx, ids, func(f kvm.Fragment) {
		g := gotFragment{blocks: f}
		if len(f) > 0 {
			g.meta = f[0].FragmentMetadata
		}
		frags = append(frags, g)
	}, func(err error) {
		errs = append(errs, err)
	})
	return frags, errs, err
}

// --- hand-built payload helpers ---

// newFakeArchiveServer serves the given bytes as the GetMediaForFragmentList
// payload, for payloads that the mock server cannot produce.
func newFakeArchiveServer(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/getDataEndpoint", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"DataEndpoint": %q}`, srv.URL)
	})
	mux.HandleFunc("/getMediaForFragmentList", func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func awsTag(fragmentNumber string, extra ...kvm.SimpleTag) kvm.Tag {
	st := append([]kvm.SimpleTag{{
		TagName:   kvm.TagNameFragmentNumber,
		TagString: fragmentNumber,
	}}, extra...)
	return kvm.Tag{SimpleTag: st}
}

func mustMarshal(t *testing.T, buf *bytes.Buffer, v interface{}) {
	t.Helper()
	if err := ebml.Marshal(v, buf); err != nil {
		t.Fatalf("Failed to marshal test payload: %v", err)
	}
}

func appendEBMLHeader(t *testing.T, buf *bytes.Buffer) {
	mustMarshal(t, buf, &struct {
		Header kvm.EBMLHeader `ebml:"EBML"`
	}{})
}

// appendSegmentHead starts an unknown-size Segment with Info, the given
// Tracks elements and Tags elements, in this order.
func appendSegmentHead(t *testing.T, buf *bytes.Buffer, tracks []kvm.Tracks, tags []kvsm.TagsTest) {
	mustMarshal(t, buf, &struct {
		Segment struct {
			Info   kvm.Info
			Tracks []kvm.Tracks
			Tags   []kvsm.TagsTest
		} `ebml:",size=unknown"`
	}{Segment: struct {
		Info   kvm.Info
		Tracks []kvm.Tracks
		Tags   []kvsm.TagsTest
	}{Tracks: tracks, Tags: tags}})
}

// appendSegmentHeadTagsFirst is like appendSegmentHead but puts the Tags
// elements before the Tracks elements.
func appendSegmentHeadTagsFirst(t *testing.T, buf *bytes.Buffer, tags []kvsm.TagsTest, tracks []kvm.Tracks) {
	mustMarshal(t, buf, &struct {
		Segment struct {
			Info   kvm.Info
			Tags   []kvsm.TagsTest
			Tracks []kvm.Tracks
		} `ebml:",size=unknown"`
	}{Segment: struct {
		Info   kvm.Info
		Tags   []kvsm.TagsTest
		Tracks []kvm.Tracks
	}{Tags: tags, Tracks: tracks}})
}

func appendCluster(t *testing.T, buf *bytes.Buffer, timecode uint64, blocks ...ebml.Block) {
	mustMarshal(t, buf, &struct {
		Cluster kvsm.ClusterTest
	}{kvsm.ClusterTest{Timecode: timecode, SimpleBlock: blocks}})
}

func appendTags(t *testing.T, buf *bytes.Buffer, tags ...kvm.Tag) {
	mustMarshal(t, buf, &struct {
		Tags kvsm.TagsTest
	}{kvsm.TagsTest{Tag: tags}})
}

// --- FragmentMetadata.Tracks: mock-server based cases ---

func TestFragmentTracks(t *testing.T) {
	t.Run("metadata carries the Tracks of the fragment", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
			Tracks:  tracksA,
		})
		cli := newTestClient(t, server.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs(kvsm.FragmentNumberFromTimecode(1000)))
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryA}, frags[0].meta.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks: %s", diff)
		}
	})

	// Tracks preceding the fragment number tag in the same document
	// is set to the fragment's metadata (single document).
	// fragments of different codecs in one request each carry their
	// own Tracks.
	t.Run("per-fragment Tracks with mixed codecs", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
			Tracks:  tracksA,
		})
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 2000, SimpleBlock: []ebml.Block{testBlock(0, 0xbb)}},
			Tracks:  tracksB,
		})
		cli := newTestClient(t, server.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs(
			kvsm.FragmentNumberFromTimecode(1000),
			kvsm.FragmentNumberFromTimecode(2000),
		))
		if len(frags) != 2 {
			t.Fatalf("expected 2 fragments, got %d", len(frags))
		}
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryA}, frags[0].meta.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks of fragment 1: %s", diff)
		}
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryB}, frags[1].meta.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks of fragment 2: %s", diff)
		}
	})

	t.Run("the last Tracks before the fragment number tag wins", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA, tracksB}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryB}, frags[0].meta.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks: %s", diff)
		}
	})

	t.Run("a tag not starting with the fragment number does not split fragments", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendTags(t, buf, kvm.Tag{SimpleTag: []kvm.SimpleTag{{TagName: "CUSTOM_KEY", TagString: "v"}}})
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryA}, frags[0].meta.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks: %s", diff)
		}
		if got := frags[0].meta.Tags["CUSTOM_KEY"].TagString; got != "v" {
			t.Fatalf("expected custom tag to be set to the fragment, got %q", got)
		}
	})

	t.Run("a document without Tracks does not inherit the previous document's", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, nil, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("2")}}})
		appendCluster(t, buf, 2000, testBlock(0, 0xbb))
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1", "2"))
		if len(frags) != 2 {
			t.Fatalf("expected 2 fragments, got %d", len(frags))
		}
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryA}, frags[0].meta.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks of fragment 1: %s", diff)
		}
		if frags[1].meta.Tracks != nil {
			t.Fatalf("expected nil Tracks for fragment 2, got %v", frags[1].meta.Tracks)
		}
	})

	t.Run("nil Tracks when the first document has no Tracks", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, nil, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		if frags[0].meta.Tracks != nil {
			t.Fatalf("expected nil Tracks, got %v", frags[0].meta.Tracks)
		}
	})

	t.Run("Tracks appearing after the fragment number tag is not used", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHeadTagsFirst(t, buf, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}}, []kvm.Tracks{tracksA})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		if frags[0].meta.Tracks != nil {
			t.Fatalf("expected nil Tracks, got %v", frags[0].meta.Tracks)
		}
	})

	t.Run("Tracks element with no TrackEntry yields length 0", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
		})
		cli := newTestClient(t, server.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs(kvsm.FragmentNumberFromTimecode(1000)))
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		if n := len(frags[0].meta.Tracks); n != 0 {
			t.Fatalf("expected length 0 Tracks, got %d", n)
		}
	})
}

// --- document boundary ---

func TestDocumentBoundary(t *testing.T) {
	t.Run("EBML header resets Tracks but does not split fragments", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, nil, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("2")}}}) // no Tracks
		appendCluster(t, buf, 2000, testBlock(0, 0xbb))
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksB}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("3")}}})
		appendCluster(t, buf, 3000, testBlock(0, 0xcc))
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1", "2", "3"))
		// handler is called once per fragment number tag, not per document
		if len(frags) != 3 {
			t.Fatalf("expected 3 fragments, got %d", len(frags))
		}
		// block split per fragment is kept even for a document
		// without Tracks
		for i, want := range []byte{0xaa, 0xbb, 0xcc} {
			if len(frags[i].blocks) != 1 || frags[i].blocks[0].Block.Data[0][0] != want {
				t.Fatalf("expected block %#x attributed to fragment %d", want, i+1)
			}
		}
		if frags[1].meta.Tracks != nil {
			t.Fatalf("expected nil Tracks for the document without Tracks, got %v", frags[1].meta.Tracks)
		}
		// Tracks of the following document is attributed after the reset
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryB}, frags[2].meta.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks of fragment 3: %s", diff)
		}
	})
}

// --- unchanged behaviors ---

func TestUnchangedBehaviors(t *testing.T) {
	t.Run("existing metadata fields are unchanged", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag(
			"91343852333",
			kvm.SimpleTag{TagName: kvm.TagNameServerTimestamp, TagString: "1700000000.5"},
			kvm.SimpleTag{TagName: kvm.TagNameProducerTimestamp, TagString: "1700000000.0"},
		)}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendTags(t, buf, kvm.Tag{SimpleTag: []kvm.SimpleTag{{TagName: "TAG_X", TagString: "v1"}}})
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, errs := fetchAll(t, cli, NewFragmentIDs("91343852333"))
		if len(errs) != 0 {
			t.Fatalf("expected no errors, got %v", errs)
		}
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		meta := frags[0].meta
		if meta.FragmentNumber != "91343852333" {
			t.Fatalf("unexpected FragmentNumber: %s", meta.FragmentNumber)
		}
		wantServer, err := kvm.ParseTimestamp("1700000000.5")
		if err != nil {
			t.Fatal(err)
		}
		wantProducer, err := kvm.ParseTimestamp("1700000000.0")
		if err != nil {
			t.Fatal(err)
		}
		if !meta.ServerTimestamp.Equal(wantServer) || !meta.ProducerTimestamp.Equal(wantProducer) {
			t.Fatalf("unexpected timestamps: %v %v", meta.ServerTimestamp, meta.ProducerTimestamp)
		}
		if meta.Tags["TAG_X"].TagString != "v1" {
			t.Fatalf("unexpected custom tags: %v", meta.Tags)
		}
	})

	t.Run("block split, order and content are unchanged", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa), testBlock(100, 0xab)}},
			Tracks:  tracksA,
		})
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 2000, SimpleBlock: []ebml.Block{testBlock(10, 0xba)}},
			Tracks:  tracksA,
		})
		cli := newTestClient(t, server.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs(
			kvsm.FragmentNumberFromTimecode(1000),
			kvsm.FragmentNumberFromTimecode(2000),
		))
		if len(frags) != 2 {
			t.Fatalf("expected 2 fragments, got %d", len(frags))
		}
		var got []kvm.BlockWithBaseTimecode
		for _, f := range frags {
			for _, b := range f.blocks {
				got = append(got, *b.BlockWithBaseTimecode)
			}
		}
		want := []kvm.BlockWithBaseTimecode{
			{Timecode: 1000, Block: testBlock(0, 0xaa)},
			{Timecode: 1000, Block: testBlock(100, 0xab)},
			{Timecode: 2000, Block: testBlock(10, 0xba)},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("unexpected blocks: %s", diff)
		}
	})

	t.Run("blocks of a fragment share the metadata pointer", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa), testBlock(100, 0xab)}},
			Tracks:  tracksA,
		})
		cli := newTestClient(t, server.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs(kvsm.FragmentNumberFromTimecode(1000)))
		if len(frags) != 1 || len(frags[0].blocks) != 2 {
			t.Fatal("expected 1 fragment with 2 blocks")
		}
		if frags[0].blocks[0].FragmentMetadata != frags[0].blocks[1].FragmentMetadata {
			t.Fatal("expected blocks to share the same FragmentMetadata pointer")
		}
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryA}, frags[0].blocks[0].FragmentMetadata.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks: %s", diff)
		}
	})

	t.Run("metadata is attributed to its own fragment", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
		})
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 2000, SimpleBlock: []ebml.Block{testBlock(0, 0xbb)}},
		})
		cli := newTestClient(t, server.URL)
		id1 := kvsm.FragmentNumberFromTimecode(1000)
		id2 := kvsm.FragmentNumberFromTimecode(2000)
		frags, _ := fetchAll(t, cli, NewFragmentIDs(id1, id2))
		if len(frags) != 2 {
			t.Fatalf("expected 2 handler calls, got %d", len(frags))
		}
		if frags[0].meta == nil || frags[0].meta.FragmentNumber != id1 {
			t.Fatalf("expected first fragment metadata %s, got %+v", id1, frags[0].meta)
		}
		if frags[1].meta == nil || frags[1].meta.FragmentNumber != id2 {
			t.Fatalf("expected second fragment metadata %s, got %+v", id2, frags[1].meta)
		}
	})

	t.Run("mock yields zero-value timestamps", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
		})
		cli := newTestClient(t, server.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs(kvsm.FragmentNumberFromTimecode(1000)))
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		if !frags[0].meta.ProducerTimestamp.IsZero() || !frags[0].meta.ServerTimestamp.IsZero() {
			t.Fatalf("expected zero-value timestamps, got %+v", frags[0].meta)
		}
	})
}

// --- errHandler ---

func TestErrHandler(t *testing.T) {
	t.Run("no error on a normal payload", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
			Tracks:  tracksA,
		})
		cli := newTestClient(t, server.URL)
		_, errs := fetchAll(t, cli, NewFragmentIDs(kvsm.FragmentNumberFromTimecode(1000)))
		if len(errs) != 0 {
			t.Fatalf("expected no errors, got %v", errs)
		}
	})

	badTimestampPayload := func(t *testing.T, tagName string) []byte {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag(
			"1",
			kvm.SimpleTag{TagName: tagName, TagString: "not-a-number"},
		)}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		return buf.Bytes()
	}

	t.Run("invalid server timestamp is notified", func(t *testing.T) {
		srv := newFakeArchiveServer(t, badTimestampPayload(t, kvm.TagNameServerTimestamp))
		cli := newTestClient(t, srv.URL)
		_, errs := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "server timestamp") {
			t.Fatalf("expected 1 server timestamp parse error, got %v", errs)
		}
	})

	t.Run("invalid producer timestamp is notified", func(t *testing.T) {
		srv := newFakeArchiveServer(t, badTimestampPayload(t, kvm.TagNameProducerTimestamp))
		cli := newTestClient(t, srv.URL)
		_, errs := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), "producer timestamp") {
			t.Fatalf("expected 1 producer timestamp parse error, got %v", errs)
		}
	})

	t.Run("fragment exception tags are notified", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, nil, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag(
			"1",
			kvm.SimpleTag{TagName: kvm.TagNameExceptionErrorCode, TagString: "404"},
			kvm.SimpleTag{TagName: kvm.TagNameExceptionMessage, TagString: "no such fragment"},
		)}}})
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		_, errs := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(errs) != 1 {
			t.Fatalf("expected 1 error, got %v", errs)
		}
		var fe *FragmentError
		if !errors.As(errs[0], &fe) {
			t.Fatalf("expected FragmentError, got %T", errs[0])
		}
		if fe.FragmentNumber != "1" || fe.Code != "404" || fe.Message != "no such fragment" {
			t.Fatalf("unexpected FragmentError contents: %+v", fe)
		}
	})

	t.Run("notification does not interfere with Tracks attribution", func(t *testing.T) {
		srv := newFakeArchiveServer(t, badTimestampPayload(t, kvm.TagNameServerTimestamp))
		cli := newTestClient(t, srv.URL)
		frags, errs := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(errs) != 1 {
			t.Fatalf("expected 1 error, got %v", errs)
		}
		if len(frags) != 1 || len(frags[0].blocks) != 1 {
			t.Fatal("expected 1 fragment with 1 block")
		}
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryA}, frags[0].meta.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks: %s", diff)
		}
	})
}

// --- error return ---

func TestUnmarshalError(t *testing.T) {
	t.Run("broken payload returns an error", func(t *testing.T) {
		broken := bytes.Repeat([]byte{0x5a, 0xc3, 0x96, 0x01}, 16)
		srv := newFakeArchiveServer(t, broken)
		cli := newTestClient(t, srv.URL)
		_, _, err := fetchAllErr(t, cli, NewFragmentIDs("1"))
		if err == nil {
			t.Fatal("expected an error for a broken payload")
		}
	})

	t.Run("normal payload returns nil or io.ErrUnexpectedEOF", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{testBlock(0, 0xaa)}},
			Tracks:  tracksA,
		})
		cli := newTestClient(t, server.URL)
		_, _, err := fetchAllErr(t, cli, NewFragmentIDs(kvsm.FragmentNumberFromTimecode(1000)))
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected nil or io.ErrUnexpectedEOF, got %v", err)
		}
	})
}

// --- godoc ---

func TestTracksGodoc(t *testing.T) {
	t.Run("Tracks field documents that it is read-only", func(t *testing.T) {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "../type.go", nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		var doc string
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "FragmentMetadata" {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return true
			}
			for _, field := range st.Fields.List {
				for _, name := range field.Names {
					if name.Name == "Tracks" && field.Doc != nil {
						doc = field.Doc.Text()
					}
				}
			}
			return false
		})
		// Only check that the read-only contract is stated, leaving the
		// exact wording free.
		if !strings.Contains(doc, "must not be modified") {
			t.Fatalf("expected Tracks godoc to state the read-only contract, got %q", doc)
		}
	})
}

// --- delivery on unmarshal error ---

func TestUnmarshalErrorDelivery(t *testing.T) {
	// parsed fragments are delivered and the consumer goroutine
	// terminates even when Unmarshal ends with an error. The call returning
	// at all (within the context deadline) proves the goroutine termination,
	// since GetMediaForFragmentList waits for it before returning.
	t.Run("parsed fragments are delivered on unmarshal error", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		buf.Write(bytes.Repeat([]byte{0x5a, 0xc3, 0x96, 0x01}, 8)) // broken trailing bytes
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _, err := fetchAllErr(t, cli, NewFragmentIDs("1"))
		if err == nil {
			t.Fatal("expected an error for the broken trailing bytes (test precondition)")
		}
		if len(frags) != 1 || len(frags[0].blocks) != 1 {
			t.Fatalf("expected the parsed fragment to be delivered despite the error, got %d fragments", len(frags))
		}
		if diff := cmp.Diff([]kvm.TrackEntry{trackEntryA}, frags[0].meta.Tracks); diff != "" {
			t.Fatalf("unexpected Tracks: %s", diff)
		}
	})
}

// appendClusterUnknown starts an unknown-size Cluster so that following bytes
// are parsed as its content (for mid-cluster error cases).
func appendClusterUnknown(t *testing.T, buf *bytes.Buffer, timecode uint64, blocks ...ebml.Block) {
	type clusterUnknown struct {
		Timecode    uint64
		SimpleBlock []ebml.Block
	}
	mustMarshal(t, buf, &struct {
		Cluster clusterUnknown `ebml:",size=unknown"`
	}{clusterUnknown{Timecode: timecode, SimpleBlock: blocks}})
}

func TestUnmarshalErrorDeliveryMore(t *testing.T) {
	broken := bytes.Repeat([]byte{0x5a, 0xc3, 0x96, 0x01}, 8)

	t.Run("all parsed fragments are delivered on a trailing error", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksB}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("2")}}})
		appendCluster(t, buf, 2000, testBlock(0, 0xbb))
		buf.Write(broken)
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _, err := fetchAllErr(t, cli, NewFragmentIDs("1", "2"))
		if err == nil {
			t.Fatal("expected an error (test precondition)")
		}
		if len(frags) != 2 || len(frags[0].blocks) != 1 || len(frags[1].blocks) != 1 {
			t.Fatalf("expected both fragments to be delivered, got %d", len(frags))
		}
	})

	t.Run("no handler call when nothing was parsed", func(t *testing.T) {
		srv := newFakeArchiveServer(t, broken)
		cli := newTestClient(t, srv.URL)
		frags, _, err := fetchAllErr(t, cli, NewFragmentIDs("1"))
		if err == nil {
			t.Fatal("expected an error (test precondition)")
		}
		if len(frags) != 0 {
			t.Fatalf("expected no handler calls, got %d", len(frags))
		}
	})

	// no goroutine leak on error returns. A leak adds at
	// least one goroutine per call, so repeated calls would grow the count.
	t.Run("no goroutine leak on unmarshal errors", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		buf.Write(broken)
		srvTrailing := newFakeArchiveServer(t, buf.Bytes())
		cliTrailing := newTestClient(t, srvTrailing.URL)
		srvBroken := newFakeArchiveServer(t, broken)
		cliBroken := newTestClient(t, srvBroken.URL)

		before := runtime.NumGoroutine()
		const n = 20
		for i := 0; i < n; i++ {
			if _, _, err := fetchAllErr(t, cliTrailing, NewFragmentIDs("1")); err == nil {
				t.Fatal("expected an error (test precondition)")
			}
			if _, _, err := fetchAllErr(t, cliBroken, NewFragmentIDs("1")); err == nil {
				t.Fatal("expected an error (test precondition)")
			}
		}
		// allow unrelated transient goroutines (http keep-alive etc.), but a
		// leak would add at least 2*n
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if runtime.NumGoroutine() < before+n {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("expected no goroutine leak: before=%d after=%d", before, runtime.NumGoroutine())
	})

	// blocks parsed before a mid-cluster error are
	// delivered, with the same contents as in the error-free case
	t.Run("blocks parsed before a mid-cluster error are delivered", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendClusterUnknown(t, buf, 1000, testBlock(0, 0xaa), testBlock(100, 0xab))
		buf.Write(broken) // breaks inside the unknown-size Cluster
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _, err := fetchAllErr(t, cli, NewFragmentIDs("1"))
		if err == nil {
			t.Fatal("expected an error (test precondition)")
		}
		if len(frags) != 1 {
			t.Fatalf("expected the partially received fragment, got %v", frags)
		}
		if frags[0].meta == nil || frags[0].meta.FragmentNumber != "1" {
			t.Fatalf("expected metadata of fragment 1, got %+v", frags[0].meta)
		}
		var got []kvm.BlockWithBaseTimecode
		for _, b := range frags[0].blocks {
			got = append(got, *b.BlockWithBaseTimecode)
		}
		want := []kvm.BlockWithBaseTimecode{
			{Timecode: 1000, Block: testBlock(0, 0xaa)},
			{Timecode: 1000, Block: testBlock(100, 0xab)},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("expected intact received blocks: %s", diff)
		}
	})

	t.Run("a complete fragment and a truncated one are both delivered", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksB}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("2")}}})
		appendClusterUnknown(t, buf, 2000, testBlock(0, 0xbb))
		buf.Write(broken)
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _, err := fetchAllErr(t, cli, NewFragmentIDs("1", "2"))
		if err == nil {
			t.Fatal("expected an error (test precondition)")
		}
		if len(frags) != 2 || len(frags[0].blocks) != 1 || len(frags[1].blocks) != 1 {
			t.Fatalf("expected both fragments delivered (the 2nd one truncated), got %v", frags)
		}
	})

	t.Run("a fragment with no received blocks is not delivered on error", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		buf.Write(broken) // breaks right after the fragment number tag
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _, err := fetchAllErr(t, cli, NewFragmentIDs("1"))
		if err == nil {
			t.Fatal("expected an error (test precondition)")
		}
		if len(frags) != 0 {
			t.Fatalf("expected no delivery for a block-less fragment, got %v", frags)
		}
	})

	t.Run("preceding complete fragments are delivered while the block-less one is not", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksB}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("2")}}})
		buf.Write(broken) // fragment "2" ends without any block
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _, err := fetchAllErr(t, cli, NewFragmentIDs("1", "2"))
		if err == nil {
			t.Fatal("expected an error (test precondition)")
		}
		if len(frags) != 1 || frags[0].meta.FragmentNumber != "1" || len(frags[0].blocks) != 1 {
			t.Fatalf("expected only fragment 1 to be delivered, got %v", frags)
		}
	})

	t.Run("a fragment whose Cluster has no blocks yet is not delivered on error", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendClusterUnknown(t, buf, 1000) // Cluster started, no blocks
		buf.Write(broken)
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _, err := fetchAllErr(t, cli, NewFragmentIDs("1"))
		if err == nil {
			t.Fatal("expected an error (test precondition)")
		}
		if len(frags) != 0 {
			t.Fatalf("expected no delivery for a fragment without blocks, got %v", frags)
		}
	})
}

// --- block-less fragments in the middle of a response ---

func TestBlocklessFragments(t *testing.T) {
	t.Run("a block-less fragment followed by a normal one is not delivered", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, nil, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000) // no blocks
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("2")}}})
		appendCluster(t, buf, 2000, testBlock(0, 0xbb))
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1", "2"))
		if len(frags) != 1 || frags[0].meta.FragmentNumber != "2" {
			t.Fatalf("expected only fragment 2 to be delivered, got %v", frags)
		}
	})

	t.Run("a block-less fragment between normal ones is not delivered", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, nil, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("2")}}})
		appendCluster(t, buf, 2000) // no blocks
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksB}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("3")}}})
		appendCluster(t, buf, 3000, testBlock(0, 0xcc))
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1", "2", "3"))
		if len(frags) != 2 || frags[0].meta.FragmentNumber != "1" || frags[1].meta.FragmentNumber != "3" {
			t.Fatalf("expected fragments 1 and 3 to be delivered, got %v", frags)
		}
	})

	t.Run("a response with only block-less fragments delivers nothing", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, nil, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000) // no blocks
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1")) // fetchAll treats nil/ErrUnexpectedEOF as success
		if len(frags) != 0 {
			t.Fatalf("expected no delivery, got %v", frags)
		}
	})
}

// --- custom tags ---

func TestCustomTags(t *testing.T) {
	t.Run("a custom tag before the first fragment number tag is ignored", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{
			{Tag: []kvm.Tag{{SimpleTag: []kvm.SimpleTag{{TagName: "CUSTOM_EARLY", TagString: "x"}}}}},
			{Tag: []kvm.Tag{awsTag("1")}},
		})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, errs := fetchAll(t, cli, NewFragmentIDs("1")) // must not panic
		if len(errs) != 0 {
			t.Fatalf("expected no errors, got %v", errs)
		}
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		if _, ok := frags[0].meta.Tags["CUSTOM_EARLY"]; ok {
			t.Fatal("expected the early custom tag to be ignored")
		}
	})

	t.Run("multiple custom tag elements of a fragment are merged", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendTags(t, buf,
			kvm.Tag{SimpleTag: []kvm.SimpleTag{{TagName: "TAG_A", TagString: "1"}}},
			kvm.Tag{SimpleTag: []kvm.SimpleTag{{TagName: "TAG_B", TagString: "2"}}},
		)
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(frags) != 1 {
			t.Fatalf("expected 1 fragment, got %d", len(frags))
		}
		tags := frags[0].meta.Tags
		if tags["TAG_A"].TagString != "1" || tags["TAG_B"].TagString != "2" {
			t.Fatalf("expected merged custom tags, got %v", tags)
		}
	})
}

func TestCustomTagsMore(t *testing.T) {
	t.Run("ignoring an early custom tag does not affect the delivery", func(t *testing.T) {
		build := func(withEarly bool) []byte {
			buf := &bytes.Buffer{}
			appendEBMLHeader(t, buf)
			var tags []kvsm.TagsTest
			if withEarly {
				tags = append(tags, kvsm.TagsTest{Tag: []kvm.Tag{{SimpleTag: []kvm.SimpleTag{{TagName: "CUSTOM_EARLY", TagString: "x"}}}}})
			}
			tags = append(tags, kvsm.TagsTest{Tag: []kvm.Tag{awsTag("1")}})
			appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, tags)
			appendCluster(t, buf, 1000, testBlock(0, 0xaa))
			return buf.Bytes()
		}
		fetch := func(payload []byte) []gotFragment {
			srv := newFakeArchiveServer(t, payload)
			cli := newTestClient(t, srv.URL)
			frags, _ := fetchAll(t, cli, NewFragmentIDs("1"))
			return frags
		}
		withEarly := fetch(build(true))
		without := fetch(build(false))
		if len(withEarly) != len(without) || len(withEarly) != 1 {
			t.Fatalf("expected same delivery: %d vs %d", len(withEarly), len(without))
		}
		if diff := cmp.Diff(without[0].meta, withEarly[0].meta); diff != "" {
			t.Fatalf("expected identical metadata: %s", diff)
		}
		if len(withEarly[0].blocks) != len(without[0].blocks) {
			t.Fatal("expected identical block delivery")
		}
	})

	t.Run("the same TagName in later custom tag elements wins", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendTags(t, buf,
			kvm.Tag{SimpleTag: []kvm.SimpleTag{{TagName: "TAG_X", TagString: "v1"}}},
			kvm.Tag{SimpleTag: []kvm.SimpleTag{{TagName: "TAG_X", TagString: "v2"}}},
		)
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1"))
		if len(frags) != 1 || frags[0].meta.Tags["TAG_X"].TagString != "v2" {
			t.Fatalf("expected the later tag to win, got %v", frags)
		}
	})

	t.Run("custom tags are not merged across fragments", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendTags(t, buf, kvm.Tag{SimpleTag: []kvm.SimpleTag{{TagName: "TAG_X", TagString: "v1"}}})
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksB}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("2")}}})
		appendCluster(t, buf, 2000, testBlock(0, 0xbb))
		appendTags(t, buf, kvm.Tag{SimpleTag: []kvm.SimpleTag{{TagName: "TAG_Y", TagString: "v2"}}})
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1", "2"))
		if len(frags) != 2 {
			t.Fatalf("expected 2 fragments, got %d", len(frags))
		}
		if _, ok := frags[0].meta.Tags["TAG_Y"]; ok {
			t.Fatal("expected TAG_Y not to leak into fragment 1")
		}
		if _, ok := frags[1].meta.Tags["TAG_X"]; ok {
			t.Fatal("expected TAG_X not to leak into fragment 2")
		}
	})

	// A FragmentTest without SimpleBlock yields a block-less document via the
	// mock server as well, and is not delivered.
	t.Run("a registered fragment without blocks is not delivered via the mock", func(t *testing.T) {
		server := kvsm.NewKinesisVideoServer()
		defer server.Close()
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 1000}, // no SimpleBlock
			Tracks:  tracksA,
		})
		server.RegisterFragment(kvsm.FragmentTest{
			Cluster: kvsm.ClusterTest{Timecode: 2000, SimpleBlock: []ebml.Block{testBlock(0, 0xbb)}},
			Tracks:  tracksB,
		})
		cli := newTestClient(t, server.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs(
			kvsm.FragmentNumberFromTimecode(1000),
			kvsm.FragmentNumberFromTimecode(2000),
		))
		if len(frags) != 1 || frags[0].meta.FragmentNumber != kvsm.FragmentNumberFromTimecode(2000) {
			t.Fatalf("expected only the fragment with blocks, got %v", frags)
		}
	})
}

func TestCustomTagAttributionAcrossDocuments(t *testing.T) {
	// a custom tag after a document boundary but before the next
	// fragment number tag belongs to the still-open previous fragment
	t.Run("custom tags across a document boundary belong to the open fragment", func(t *testing.T) {
		buf := &bytes.Buffer{}
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksA}, []kvsm.TagsTest{{Tag: []kvm.Tag{awsTag("1")}}})
		appendCluster(t, buf, 1000, testBlock(0, 0xaa))
		appendEBMLHeader(t, buf)
		appendSegmentHead(t, buf, []kvm.Tracks{tracksB}, []kvsm.TagsTest{
			{Tag: []kvm.Tag{{SimpleTag: []kvm.SimpleTag{{TagName: "TAG_Z", TagString: "v3"}}}}},
			{Tag: []kvm.Tag{awsTag("2")}},
		})
		appendCluster(t, buf, 2000, testBlock(0, 0xbb))
		srv := newFakeArchiveServer(t, buf.Bytes())
		cli := newTestClient(t, srv.URL)
		frags, _ := fetchAll(t, cli, NewFragmentIDs("1", "2"))
		if len(frags) != 2 {
			t.Fatalf("expected 2 fragments, got %d", len(frags))
		}
		if frags[0].meta.Tags["TAG_Z"].TagString != "v3" {
			t.Fatalf("expected TAG_Z to belong to the open fragment 1, got %v", frags[0].meta.Tags)
		}
		if _, ok := frags[1].meta.Tags["TAG_Z"]; ok {
			t.Fatal("expected TAG_Z not to belong to fragment 2")
		}
	})
}
