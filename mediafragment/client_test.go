// Copyright 2025 SEQSENSE, Inc.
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
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/at-wat/ebml-go"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	kvm "github.com/seqsense/kinesisvideomanager/v2"
	kvsm "github.com/seqsense/kinesisvideomanager/v2/kvsmockserver"
)

func TestListFragments(t *testing.T) {
	var serverTimestampOrigin float64 = 100
	server := kvsm.NewKinesisVideoServer(kvsm.WithTimestampOrigin(0, serverTimestampOrigin))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	cfg := aws.Config{
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", "token"),
		Region:       "ap-northeast-1",
		BaseEndpoint: &server.URL,
	}
	cli, err := New(ctx, kvm.StreamName("test-stream"), cfg)
	if err != nil {
		t.Fatalf("Failed to create new client: %v", err)
	}

	assertNumFragments := func(t *testing.T, num int, opt ListFragmentsOption) {
		t.Helper()
		list, err := cli.ListFragments(ctx, opt)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(list.Fragments); n != num {
			t.Fatalf("Expected %d fragments, got %d fragments", num, n)
		}
	}

	assertNumFragments(t, 0, WithServerTimestampRange(time.Unix(102, 0), time.Unix(103, 0)))
	assertNumFragments(t, 0, WithProducerTimestampRange(time.Unix(2, 0), time.Unix(3, 0)))

	testData := []kvsm.FragmentTest{
		{Cluster: kvsm.ClusterTest{Timecode: 1000}},
		{Cluster: kvsm.ClusterTest{Timecode: 2000}},
		{Cluster: kvsm.ClusterTest{Timecode: 3000}},
		{Cluster: kvsm.ClusterTest{Timecode: 4000}},
	}
	for _, f := range testData {
		server.RegisterFragment(f)
	}

	assertNumFragments(t, 2, WithServerTimestampRange(time.Unix(102, 0), time.Unix(103, 0)))
	assertNumFragments(t, 2, WithProducerTimestampRange(time.Unix(2, 0), time.Unix(3, 0)))
}

func TestGetMediaForFragmentList(t *testing.T) {
	var serverTimestampOrigin float64 = 100
	server := kvsm.NewKinesisVideoServer(kvsm.WithTimestampOrigin(0, serverTimestampOrigin))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	cfg := aws.Config{
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", "token"),
		Region:       "ap-northeast-1",
		BaseEndpoint: &server.URL,
	}
	cli, err := New(ctx, kvm.StreamName("test-stream"), cfg)
	if err != nil {
		t.Fatalf("Failed to create new client: %v", err)
	}

	newBlock := func(timecode int16) ebml.Block {
		return ebml.Block{
			TrackNumber: 1,
			Timecode:    timecode,
			Data:        [][]byte{{0xaa, 0xbb, 0xcc}},
		}
	}
	testData := []kvsm.FragmentTest{
		{Cluster: kvsm.ClusterTest{
			Timecode:    1000,
			SimpleBlock: []ebml.Block{newBlock(0), newBlock(100)},
		}},
		{Cluster: kvsm.ClusterTest{
			Timecode:    2000,
			SimpleBlock: []ebml.Block{newBlock(10), newBlock(110)},
		}},
		{Cluster: kvsm.ClusterTest{
			Timecode:    3000,
			SimpleBlock: []ebml.Block{newBlock(20), newBlock(120)},
		}},
		{Cluster: kvsm.ClusterTest{
			Timecode:    4000,
			SimpleBlock: []ebml.Block{newBlock(30), newBlock(130)},
		}},
	}
	for _, f := range testData {
		server.RegisterFragment(f)
	}

	var blocks []kvm.BlockWithBaseTimecode
	if err := cli.GetMediaForFragmentList(ctx,
		NewFragmentIDs(kvsm.FragmentNumberFromTimecode(2000), kvsm.FragmentNumberFromTimecode(3000)),
		func(f kvm.Fragment) {
			for _, b := range f {
				blocks = append(blocks, *b.BlockWithBaseTimecode)
			}
		}, func(err error) {
			t.Error(err)
		}); err != nil {
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			// HTTP response reader returns EOF to the successful read with data
			// and ebml-go return unexpected EOF. Temporary ignore unexpected EOF error.
			// https://github.com/at-wat/ebml-go/issues/193
			t.Error(err)
		}
	}

	expectedBlocks := []kvm.BlockWithBaseTimecode{
		{Timecode: 2000, Block: newBlock(10)},
		{Timecode: 2000, Block: newBlock(110)},
		{Timecode: 3000, Block: newBlock(20)},
		{Timecode: 3000, Block: newBlock(120)},
	}

	if diff := cmp.Diff(expectedBlocks, blocks); diff != "" {
		t.Errorf("Unexpected blocks: %s", diff)
	}
}

func TestGetMediaForFragmentListTracks(t *testing.T) {
	server := kvsm.NewKinesisVideoServer()
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	cfg := aws.Config{
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", "token"),
		Region:       "ap-northeast-1",
		BaseEndpoint: &server.URL,
	}
	cli, err := New(ctx, kvm.StreamName("test-stream"), cfg)
	if err != nil {
		t.Fatalf("Failed to create new client: %v", err)
	}

	vp8 := []kvm.TrackEntry{{TrackNumber: 1, CodecID: "V_VP8"}}
	av1 := []kvm.TrackEntry{{TrackNumber: 1, CodecID: "V_AV1"}}
	block := ebml.Block{TrackNumber: 1, Data: [][]byte{{0xaa}}}
	server.RegisterFragment(kvsm.FragmentTest{
		Cluster: kvsm.ClusterTest{Timecode: 1000, SimpleBlock: []ebml.Block{block}},
		Tracks:  kvm.Tracks{TrackEntry: vp8},
	})
	server.RegisterFragment(kvsm.FragmentTest{
		Cluster: kvsm.ClusterTest{Timecode: 2000, SimpleBlock: []ebml.Block{block}},
		Tracks:  kvm.Tracks{TrackEntry: av1},
	})
	// fragment without TrackEntry must not inherit the Tracks of the previous one
	server.RegisterFragment(kvsm.FragmentTest{
		Cluster: kvsm.ClusterTest{Timecode: 3000, SimpleBlock: []ebml.Block{block}},
	})

	var tracks [][]kvm.TrackEntry
	if err := cli.GetMediaForFragmentList(ctx,
		NewFragmentIDs(
			kvsm.FragmentNumberFromTimecode(1000),
			kvsm.FragmentNumberFromTimecode(2000),
			kvsm.FragmentNumberFromTimecode(3000),
		),
		func(f kvm.Fragment) {
			tracks = append(tracks, f[0].FragmentMetadata.Tracks)
		}, func(err error) {
			t.Error(err)
		}); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		// https://github.com/at-wat/ebml-go/issues/193
		t.Error(err)
	}

	expected := [][]kvm.TrackEntry{vp8, av1, nil}
	if diff := cmp.Diff(expected, tracks, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("Unexpected Tracks: %s", diff)
	}
}
