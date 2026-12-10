// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package vpc_connection

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/kafka"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/kafka/types"

	svcapitypes "github.com/aws-controllers-k8s/kafka-controller/apis/v1alpha1"
)

func TestSDKDeleteGuardOnState(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	rm := &resourceManager{
		metrics: ackmetrics.NewMetrics("kafka"),
		sdkapi: svcsdk.New(svcsdk.Options{
			Region:       "us-west-2",
			BaseEndpoint: aws.String(srv.URL),
			Credentials:  aws.AnonymousCredentials{},
		}),
	}

	tests := []struct {
		state       svcsdktypes.VpcConnectionState
		wantRequeue bool
	}{
		{svcsdktypes.VpcConnectionStateCreating, true},
		{svcsdktypes.VpcConnectionStateDeactivating, true},
		{svcsdktypes.VpcConnectionStateDeleting, true},
		{svcsdktypes.VpcConnectionStateRejecting, true},
		{svcsdktypes.VpcConnectionStateAvailable, false},
		{svcsdktypes.VpcConnectionStateFailed, false},
		{svcsdktypes.VpcConnectionStateInactive, false},
		{svcsdktypes.VpcConnectionStateRejected, false},
	}
	for _, tc := range tests {
		t.Run(string(tc.state), func(t *testing.T) {
			atomic.StoreInt32(&calls, 0)
			arn := ackv1alpha1.AWSResourceName("arn:aws:kafka:us-west-2:111122223333:vpc-connection/x")
			r := &resource{ko: &svcapitypes.VPCConnection{}}
			r.ko.Status.State = aws.String(string(tc.state))
			r.ko.Status.ACKResourceMetadata = &ackv1alpha1.ResourceMetadata{ARN: &arn}

			_, err := rm.sdkDelete(context.Background(), r)

			var rq *ackrequeue.RequeueNeededAfter
			isRequeue := errors.As(err, &rq)
			if isRequeue != tc.wantRequeue {
				t.Fatalf("requeue = %v (err %v), want %v", isRequeue, err, tc.wantRequeue)
			}
			wantCalls := int32(1)
			if tc.wantRequeue {
				wantCalls = 0
			}
			if got := atomic.LoadInt32(&calls); got != wantCalls {
				t.Errorf("DeleteVpcConnection calls = %d, want %d", got, wantCalls)
			}
			if !tc.wantRequeue && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}
