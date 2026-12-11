// Copyright 2020 SEQSENSE, Inc.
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
	"fmt"
	"sync"
	"time"

	"github.com/at-wat/ebml-go"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kinesisvideo"
	kinesisvideo_types "github.com/aws/aws-sdk-go-v2/service/kinesisvideo/types"
	kvam "github.com/aws/aws-sdk-go-v2/service/kinesisvideoarchivedmedia"
	kvam_types "github.com/aws/aws-sdk-go-v2/service/kinesisvideoarchivedmedia/types"

	kvm "github.com/seqsense/kinesisvideomanager/v2"
)

type Client struct {
	streamID                      kvm.StreamID
	clientListFragments           *kvam.Client
	clientGetMediaForFragmentList *kvam.Client
}

type FragmentError struct {
	FragmentNumber string
	Code           string
	Message        string
}

func (e *FragmentError) Error() string {
	return fmt.Sprintf("fragmentNumber:%s code:%s message:%s", e.FragmentNumber, e.Code, e.Message)
}

// New creates a KVS media fragment client.
// Passed context is used only to get the KVS data endpoint
// and does not control the future data read session.
func New(ctx context.Context, streamID kvm.StreamID, cfg aws.Config) (*Client, error) {
	kv := kinesisvideo.NewFromConfig(cfg)

	epListFragments, err := kv.GetDataEndpoint(ctx,
		&kinesisvideo.GetDataEndpointInput{
			APIName:    kinesisvideo_types.APINameListFragments,
			StreamName: streamID.StreamName(),
		},
	)
	if err != nil {
		return nil, err
	}
	clientListFragments := kvam.NewFromConfig(cfg, func(o *kvam.Options) {
		o.BaseEndpoint = epListFragments.DataEndpoint
		// BaseEndpoint is already resolved based on AWS_USE_DUALSTACK_ENDPOINT.
		// Need to disable dualstack flag to avoid endpoint resolve rule error.
		o.EndpointOptions.UseDualStackEndpoint = aws.DualStackEndpointStateDisabled
	})

	epGetMediaForFragmentList, err := kv.GetDataEndpoint(ctx,
		&kinesisvideo.GetDataEndpointInput{
			APIName:    kinesisvideo_types.APINameGetMediaForFragmentList,
			StreamName: streamID.StreamName(),
		},
	)
	if err != nil {
		return nil, err
	}
	clientGetMediaForFragmentList := kvam.NewFromConfig(cfg, func(o *kvam.Options) {
		o.BaseEndpoint = epGetMediaForFragmentList.DataEndpoint
		// BaseEndpoint is already resolved based on AWS_USE_DUALSTACK_ENDPOINT.
		// Need to disable dualstack flag to avoid endpoint resolve rule error.
		o.EndpointOptions.UseDualStackEndpoint = aws.DualStackEndpointStateDisabled
	})

	return &Client{
		streamID:                      streamID,
		clientListFragments:           clientListFragments,
		clientGetMediaForFragmentList: clientGetMediaForFragmentList,
	}, nil
}

func (c *Client) ListFragments(ctx context.Context, opts ...ListFragmentsOption) (*ListFragmentsOutput, error) {
	input := &kvam.ListFragmentsInput{
		StreamName: c.streamID.StreamName(),
	}
	for _, o := range opts {
		o(input)
	}

	out, err := c.clientListFragments.ListFragments(ctx, input)
	if err != nil {
		return nil, err
	}

	/*
	 * Sort fragments because they are not sorted.
	 * see: https://docs.aws.amazon.com/kinesisvideostreams/latest/dg/API_reader_ListFragments.html#API_reader_ListFragments_ResponseElements
	 *  > Results are in no specific order, even across pages.
	 */
	ret := ListFragmentsOutput{ListFragmentsOutput: out}
	ret.Sort()
	return &ret, nil
}

// GetMediaForFragmentList fetches the media of the given fragments and calls
// handler once per fragment with its blocks and shared FragmentMetadata
// (including Tracks of the fragment's MKV document). Fragments without any
// received block (e.g. exception-only documents) are not delivered. When the
// payload parsing ends with an error, the blocks received so far are still
// delivered before the error is returned, so a non-nil error may accompany
// partially delivered fragments. Due to a known ebml-go behavior
// (at-wat/ebml-go#193), io.ErrUnexpectedEOF may be returned even for a
// successfully read payload.
func (c *Client) GetMediaForFragmentList(ctx context.Context, fragments FragmentIDs, handler func(kvm.Fragment), errHandler func(error)) error {
	out, err := c.clientGetMediaForFragmentList.GetMediaForFragmentList(ctx, &kvam.GetMediaForFragmentListInput{
		Fragments:  fragments,
		StreamName: c.streamID.StreamName(),
	})
	if err != nil {
		return err
	}
	defer out.Payload.Close()

	chHeader := make(chan kvm.EBMLHeader)
	chTracks := make(chan kvm.Tracks)
	chBlock := make(chan ebml.Block)
	chTimecode := make(chan uint64)
	chTag := make(chan *kvm.Tag)
	var fragment kvm.Fragment
	var metadata *kvm.FragmentMetadata
	done := sync.WaitGroup{}
	done.Add(1)
	go func() {
		defer func() {
			// A fragment without a fragment number tag (metadata == nil) or
			// without any block is not delivered, same as the mid-stream
			// switch below.
			if metadata != nil && len(fragment) > 0 {
				handler(fragment)
			}
			done.Done()
		}()

		var baseTimecode uint64
		// tracks of the current MKV document, to be set to the metadata of
		// the fragments that follow in the same document
		var tracks []kvm.TrackEntry
		for {
			select {
			case <-chHeader:
				// new MKV document; tracks and the cluster base timecode of
				// the previous document don't carry over
				tracks = nil
				baseTimecode = 0
			case tr := <-chTracks:
				tracks = tr.TrackEntry
			case tag := <-chTag:
				if len(tag.SimpleTag) == 0 {
					break
				}
				switch tag.SimpleTag[0].TagName {
				case kvm.TagNameFragmentNumber:
					// start new fragment. A fragment without any received
					// block (e.g. an exception-only document) is not
					// delivered.
					if metadata != nil && len(fragment) > 0 {
						handler(fragment)
					}
					fragment = nil

					metadata = &kvm.FragmentMetadata{Tracks: tracks}
					var err *FragmentError
					for _, t := range tag.SimpleTag {
						switch t.TagName {
						case kvm.TagNameFragmentNumber:
							metadata.FragmentNumber = t.TagString
						case kvm.TagNameServerTimestamp:
							ts, err := kvm.ParseTimestamp(t.TagString)
							if err != nil {
								errHandler(fmt.Errorf("failed to parse server timestamp (%s): %w", t.TagString, err))
							}
							metadata.ServerTimestamp = ts
						case kvm.TagNameProducerTimestamp:
							ts, err := kvm.ParseTimestamp(t.TagString)
							if err != nil {
								errHandler(fmt.Errorf("failed to parse producer timestamp (%s): %w", t.TagString, err))
							}
							metadata.ProducerTimestamp = ts
						case kvm.TagNameExceptionErrorCode:
							if err == nil {
								err = &FragmentError{
									FragmentNumber: metadata.FragmentNumber,
								}
							}
							err.Code = t.TagString
						case kvm.TagNameExceptionMessage:
							if err == nil {
								err = &FragmentError{
									FragmentNumber: metadata.FragmentNumber,
								}
							}
							err.Message = t.TagString
						}
					}
					if err != nil {
						errHandler(err)
					}
				default:
					// Set custom tags. Tags appearing before the first
					// fragment number tag are ignored; multiple custom Tag
					// elements of a fragment are merged (the last one wins
					// for the same TagName).
					if metadata == nil {
						break
					}
					if metadata.Tags == nil {
						metadata.Tags = make(map[string]kvm.SimpleTag)
					}
					for _, t := range tag.SimpleTag {
						metadata.Tags[t.TagName] = t
					}
				}
			case baseTimecode = <-chTimecode:
			case block, ok := <-chBlock:
				if !ok {
					return
				}
				b := &kvm.BlockWithMetadata{
					FragmentMetadata: metadata,
					BlockWithBaseTimecode: &kvm.BlockWithBaseTimecode{
						Timecode: baseTimecode,
						Block:    block,
					},
				}
				fragment = append(fragment, b)
			}
		}
	}()

	data := &mediaContainer{}
	data.Header = chHeader
	data.Segment.Tracks = chTracks
	data.Segment.Cluster.Timecode = chTimecode
	data.Segment.Cluster.SimpleBlock = chBlock
	data.Segment.Tags.Tag = chTag
	// Stop the consumer goroutine even when Unmarshal fails, so that the
	// already parsed blocks of the last fragment are delivered and the
	// goroutine doesn't leak. The error itself is still returned as is.
	err = ebml.Unmarshal(out.Payload, data)
	close(chBlock)
	done.Wait()
	return err
}

// mediaContainer is a kvm.Container variant for the GetMediaForFragmentList
// payload, which repeats a complete MKV document per fragment. The EBML
// header and Tracks are received through channels to observe the document
// boundaries and the Tracks element of each document.
type mediaContainer struct {
	Header  chan kvm.EBMLHeader `ebml:"EBML"`
	Segment mediaSegment        `ebml:",size=unknown"`
}

type mediaSegment struct {
	Info    kvm.Info
	Tracks  chan kvm.Tracks
	Cluster kvm.Cluster `ebml:",size=unknown"`
	Tags    kvm.Tags
}

type ListFragmentsOption func(input *kvam.ListFragmentsInput)

func WithNextToken(nextToken *string) ListFragmentsOption {
	return func(input *kvam.ListFragmentsInput) {
		input.NextToken = nextToken
	}
}

func WithServerTimestampRange(startTime, endTime time.Time) ListFragmentsOption {
	return func(input *kvam.ListFragmentsInput) {
		input.FragmentSelector = &kvam_types.FragmentSelector{
			FragmentSelectorType: kvam_types.FragmentSelectorTypeServerTimestamp,
			TimestampRange: &kvam_types.TimestampRange{
				StartTimestamp: aws.Time(startTime),
				EndTimestamp:   aws.Time(endTime),
			},
		}
	}
}

func WithProducerTimestampRange(startTime, endTime time.Time) ListFragmentsOption {
	return func(input *kvam.ListFragmentsInput) {
		input.FragmentSelector = &kvam_types.FragmentSelector{
			FragmentSelectorType: kvam_types.FragmentSelectorTypeProducerTimestamp,
			TimestampRange: &kvam_types.TimestampRange{
				StartTimestamp: aws.Time(startTime),
				EndTimestamp:   aws.Time(endTime),
			},
		}
	}
}

func WithMaxResults(maxResults int64) ListFragmentsOption {
	return func(input *kvam.ListFragmentsInput) {
		input.MaxResults = aws.Int64(maxResults)
	}
}
