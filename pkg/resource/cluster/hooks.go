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

package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	svcapitypes "github.com/aws-controllers-k8s/kafka-controller/apis/v1alpha1"
	"github.com/aws-controllers-k8s/kafka-controller/pkg/adoption"
	"github.com/aws-controllers-k8s/kafka-controller/pkg/sync"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	ackutil "github.com/aws-controllers-k8s/runtime/pkg/util"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/kafka"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/kafka/types"
	smithy "github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"
)

var (
	// TerminalStatuses are the status strings that are terminal states for a
	// cluster.
	TerminalStatuses = []string{
		string(svcsdktypes.ClusterStateDeleting),
		string(svcsdktypes.ClusterStateFailed),
	}
	RequeueAfterUpdateDuration = 15 * time.Second
)

var (
	requeueWaitWhileDeleting = ackrequeue.NeededAfter(
		fmt.Errorf("cluster in '%s' state, cannot be modified or deleted", string(svcsdktypes.ClusterStateDeleting)),
		ackrequeue.DefaultRequeueAfterDuration,
	)
	requeueWaitWhileCreating = ackrequeue.NeededAfter(
		fmt.Errorf("cluster in '%s' state, cannot be modified or deleted", string(svcsdktypes.ClusterStateCreating)),
		ackrequeue.DefaultRequeueAfterDuration,
	)
)

// requeueWaitUntilCanModify returns a `ackrequeue.RequeueNeededAfter` struct
// explaining the cluster cannot be modified until it reaches an ACTIVE status.
func requeueWaitUntilCanModify(r *resource) *ackrequeue.RequeueNeededAfter {
	msg := fmt.Sprintf(
		"Cluster in '%s' state, cannot be modified until '%s'.",
		getState(r.ko.Status.State), string(svcsdktypes.ClusterStateActive),
	)
	return ackrequeue.NeededAfter(
		errors.New(msg),
		ackrequeue.DefaultRequeueAfterDuration,
	)
}

// getState returns the cluster state, or "Unknown" when the API has not
// reported one yet.
func getState(state *string) string {
	if state == nil {
		return "Unknown"
	}
	return *state
}

// clusterHasTerminalStatus returns whether the supplied cluster is in a
// terminal state
func clusterHasTerminalStatus(r *resource) bool {
	if r.ko.Status.State == nil {
		return false
	}
	cs := *r.ko.Status.State
	for _, s := range TerminalStatuses {
		if cs == s {
			return true
		}
	}
	return false
}

// clusterActive returns true if the supplied cluster is in an
// active status
func clusterActive(r *resource) bool {
	if r.ko.Status.State == nil {
		return false
	}
	cs := *r.ko.Status.State
	return cs == string(svcsdktypes.ClusterStateActive)
}

// clusterCreating returns true if the supplied cluster is in the process
// of being created
func clusterCreating(r *resource) bool {
	if r.ko.Status.State == nil {
		return false
	}
	cs := *r.ko.Status.State
	return cs == strings.ToLower(string(svcsdktypes.ClusterStateCreating))
}

// clusterDeleting returns true if the supplied cluster is in the process
// of being deleted
func clusterDeleting(r *resource) bool {
	if r.ko.Status.State == nil {
		return false
	}
	cs := *r.ko.Status.State
	return cs == strings.ToLower(string(svcsdktypes.ClusterStateDeleting))
}

// requeueAfterAsyncUpdate returns a `ackrequeue.RequeueNeededAfter` struct
// explaining the cluster cannot be modified until after the asynchronous update
// has (first, started and then) completed and the cluster reaches an active
// status.
func requeueAfterAsyncUpdate() *ackrequeue.RequeueNeededAfter {
	return ackrequeue.NeededAfter(
		fmt.Errorf("cluster has started asynchronously updating, cannot be modified until '%s'",
			"Active"),
		RequeueAfterUpdateDuration,
	)
}

func (rm *resourceManager) customUpdate(
	ctx context.Context,
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) (updated *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.customUpdate")
	defer func() { exit(err) }()

	// For asynchronous updates, latest(from ReadOne) contains the
	// outdate values for Spec fields. However the status(Cluster status)
	// is correct inside latest.
	// So we construct the updatedRes object from the desired resource to
	// obtain correct spec fields and then copy the status from latest.
	updatedRes := rm.concreteResource(desired.DeepCopy())

	// Copy status from latest since it has the current cluster state
	updatedRes.ko.Status = latest.ko.Status

	if !clusterActive(latest) {
		msg := "Cluster is in '" + getState(latest.ko.Status.State) + "' state"
		ackcondition.SetSynced(updatedRes, corev1.ConditionFalse, &msg, nil)
		if clusterHasTerminalStatus(latest) {
			ackcondition.SetTerminal(updatedRes, corev1.ConditionTrue, &msg, nil)
			return updatedRes, nil
		}
		return updatedRes, requeueWaitUntilCanModify(latest)
	}

	switch {
	case delta.DifferentAt("Spec.Policy"):
		// Pass updatedRes (the object customUpdate returns) so the synced
		// condition set inside syncClusterPolicy lands on the returned
		// resource, matching the Spec.AssociatedSCRAMSecrets branch below.
		if err = rm.syncClusterPolicy(ctx, updatedRes, latest); err != nil {
			return updatedRes, err
		}
		return updatedRes, requeueAfterAsyncUpdate()

	case delta.DifferentAt("Spec.Tags"):
		if err = sync.Tags(
			ctx,
			desired.ko.Spec.Tags, latest.ko.Spec.Tags,
			(*string)(latest.ko.Status.ACKResourceMetadata.ARN),
			convertToOrderedACKTags, rm.sdkapi, rm.metrics,
		); err != nil {
			return updatedRes, nil
		}
		return updatedRes, requeueAfterAsyncUpdate()

	case delta.DifferentAt("Spec.ClientAuthentication"):
		return rm.updateClientAuthentication(ctx, updatedRes, latest)
	case delta.DifferentAt("Spec.AssociatedSCRAMSecrets"):
		// Defense in depth: when the SCRAM secret associations are managed
		// externally we must never associate or disassociate any secret.
		// customPostCompare already strips Spec.AssociatedSCRAMSecrets from the
		// delta in that case, so this branch should not be reached, but we
		// guard here as well in case any path still observes a difference.
		if isSCRAMSecretsManagedExternally(desired.ko) {
			rlog.Debug(
				"ignoring difference in associatedSCRAMSecrets as it is managed by an external entity",
				"annotation", svcapitypes.AssociatedSCRAMSecretsManagedByAnnotation,
			)
			return updatedRes, nil
		}
		err = rm.syncAssociatedScramSecrets(ctx, updatedRes, latest)
		if err != nil {
			return latest, err
		}
		return updatedRes, requeueAfterAsyncUpdate()

	case delta.DifferentAt("Spec.BrokerNodeGroupInfo.StorageInfo.EBSStorageInfo.VolumeSize"):
		return rm.updateBrokerStorage(ctx, updatedRes, latest)

	case delta.DifferentAt("Spec.StorageMode"):
		return rm.updateStorageMode(ctx, updatedRes, latest)

	case delta.DifferentAt("Spec.BrokerNodeGroupInfo.InstanceType"):
		return rm.updateBrokerType(ctx, desired, latest)

	case delta.DifferentAt("Spec.NumberOfBrokerNodes"):
		return rm.updateNumberOfBrokerNodes(ctx, desired, latest)

	case delta.DifferentAt("Spec.Rebalancing"):
		return rm.updateRebalancing(ctx, desired, latest)

	case delta.DifferentAt("Spec.BrokerNodeGroupInfo.ConnectivityInfo.NetworkType") ||
		delta.DifferentAt("Spec.BrokerNodeGroupInfo.ConnectivityInfo.VPCConnectivity"):
		return rm.updateConnectivity(ctx, desired, latest)

	case delta.DifferentAt("Spec.KafkaVersion"):
		return rm.updateKafkaVersion(ctx, desired, latest)

	case delta.DifferentAt("Spec.ConfigurationInfo"):
		return rm.updateClusterConfiguration(ctx, desired, latest)

	case delta.DifferentAt("Spec.EnhancedMonitoring") ||
		delta.DifferentAt("Spec.LoggingInfo") ||
		delta.DifferentAt("Spec.OpenMonitoring"):
		return rm.updateMonitoring(ctx, desired, latest)
	}

	return updatedRes, nil
}

// updateNumberOfBrokerNodes updates the number of broker
// nodes for the kafka cluster
func (rm *resourceManager) updateNumberOfBrokerNodes(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateNumberOfBrokerNodes")
	defer func() { exit(err) }()

	_, err = rm.sdkapi.UpdateBrokerCount(ctx, &svcsdk.UpdateBrokerCountInput{
		ClusterArn:                (*string)(latest.ko.Status.ACKResourceMetadata.ARN),
		CurrentVersion:            latest.ko.Status.CurrentVersion,
		TargetNumberOfBrokerNodes: int32OrNil(desired.ko.Spec.NumberOfBrokerNodes),
	})
	rm.metrics.RecordAPICall("UPDATE", "UpdateBrokerCount", err)
	if err != nil {
		return latest, err
	}
	message := "kafka is updating broker number of broker nodes"
	ackcondition.SetSynced(updatedRes, corev1.ConditionFalse, &message, nil)

	return desired, requeueAfterAsyncUpdate()
}

// updateBrokerType updates the broker type of the
// kafka cluster
func (rm *resourceManager) updateBrokerType(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateBrokerType")
	defer func() { exit(err) }()
	_, err = rm.sdkapi.UpdateBrokerType(ctx, &svcsdk.UpdateBrokerTypeInput{
		ClusterArn:         (*string)(latest.ko.Status.ACKResourceMetadata.ARN),
		CurrentVersion:     latest.ko.Status.CurrentVersion,
		TargetInstanceType: desired.ko.Spec.BrokerNodeGroupInfo.InstanceType,
	})
	rm.metrics.RecordAPICall("UPDATE", "UpdateBrokerType", err)
	if err != nil {
		return nil, err
	}
	message := "kafka is updating broker instanceType"
	ackcondition.SetSynced(updatedRes, corev1.ConditionFalse, &message, nil)

	return desired, requeueAfterAsyncUpdate()
}

// updateConnectivity updates the connectivity configuration
// of the kafka cluster (e.g. NetworkType)
func (rm *resourceManager) updateConnectivity(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateConnectivity")
	defer func() { exit(err) }()

	input := &svcsdk.UpdateConnectivityInput{
		ClusterArn:     (*string)(latest.ko.Status.ACKResourceMetadata.ARN),
		CurrentVersion: latest.ko.Status.CurrentVersion,
	}
	if desired.ko.Spec.BrokerNodeGroupInfo != nil &&
		desired.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo != nil {
		ci := &svcsdktypes.ConnectivityInfo{}
		if desired.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.NetworkType != nil {
			ci.NetworkType = svcsdktypes.NetworkType(*desired.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.NetworkType)
		}
		if desired.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess != nil &&
			desired.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess.Type != nil {
			ci.PublicAccess = &svcsdktypes.PublicAccess{
				Type: desired.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess.Type,
			}
		}
		// Translate the desired VPC connectivity auth configuration. VPC
		// connectivity auth is created disabled and enabled here (once the
		// cluster is ACTIVE) via UpdateConnectivity.
		if vc := desired.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.VPCConnectivity; vc != nil {
			vpcConn := &svcsdktypes.VpcConnectivity{}
			if vc.ClientAuthentication != nil {
				ca := &svcsdktypes.VpcConnectivityClientAuthentication{}
				if vc.ClientAuthentication.SASL != nil {
					sasl := &svcsdktypes.VpcConnectivitySasl{}
					if vc.ClientAuthentication.SASL.IAM != nil {
						sasl.Iam = &svcsdktypes.VpcConnectivityIam{
							Enabled: vc.ClientAuthentication.SASL.IAM.Enabled,
						}
					}
					if vc.ClientAuthentication.SASL.SCRAM != nil {
						sasl.Scram = &svcsdktypes.VpcConnectivityScram{
							Enabled: vc.ClientAuthentication.SASL.SCRAM.Enabled,
						}
					}
					ca.Sasl = sasl
				}
				if vc.ClientAuthentication.TLS != nil {
					ca.Tls = &svcsdktypes.VpcConnectivityTls{
						Enabled: vc.ClientAuthentication.TLS.Enabled,
					}
				}
				vpcConn.ClientAuthentication = ca
			}
			ci.VpcConnectivity = vpcConn
		}
		input.ConnectivityInfo = ci
	}
	_, err = rm.sdkapi.UpdateConnectivity(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "UpdateConnectivity", err)
	if err != nil {
		return nil, err
	}
	message := "kafka is updating connectivity"
	ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)
	return desired, requeueAfterAsyncUpdate()
}

// updateRebalancing updates the intelligent rebalancing status
// of the kafka cluster (Express brokers only)
func (rm *resourceManager) updateRebalancing(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateRebalancing")
	defer func() { exit(err) }()

	input := &svcsdk.UpdateRebalancingInput{
		ClusterArn:     (*string)(latest.ko.Status.ACKResourceMetadata.ARN),
		CurrentVersion: latest.ko.Status.CurrentVersion,
	}
	if desired.ko.Spec.Rebalancing != nil && desired.ko.Spec.Rebalancing.Status != nil {
		input.Rebalancing = &svcsdktypes.Rebalancing{
			Status: svcsdktypes.RebalancingStatus(*desired.ko.Spec.Rebalancing.Status),
		}
	}
	_, err = rm.sdkapi.UpdateRebalancing(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "UpdateRebalancing", err)
	if err != nil {
		return nil, err
	}
	message := "kafka is updating rebalancing status"
	ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)
	return desired, requeueAfterAsyncUpdate()
}

// updateClusterConfiguration updates the cluster configuration
// (ARN and revision) for the kafka cluster
func (rm *resourceManager) updateClusterConfiguration(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateClusterConfiguration")
	defer func() { exit(err) }()

	input := &svcsdk.UpdateClusterConfigurationInput{
		ClusterArn:     (*string)(latest.ko.Status.ACKResourceMetadata.ARN),
		CurrentVersion: latest.ko.Status.CurrentVersion,
	}
	if desired.ko.Spec.ConfigurationInfo != nil {
		input.ConfigurationInfo = &svcsdktypes.ConfigurationInfo{
			Arn:      desired.ko.Spec.ConfigurationInfo.ARN,
			Revision: desired.ko.Spec.ConfigurationInfo.Revision,
		}
	}
	_, err = rm.sdkapi.UpdateClusterConfiguration(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "UpdateClusterConfiguration", err)
	if err != nil {
		return nil, err
	}
	message := "kafka is updating cluster configuration"
	ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)
	return desired, requeueAfterAsyncUpdate()
}

// updateKafkaVersion updates the Apache Kafka version
// for the kafka cluster
func (rm *resourceManager) updateKafkaVersion(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateKafkaVersion")
	defer func() { exit(err) }()

	input := &svcsdk.UpdateClusterKafkaVersionInput{
		ClusterArn:         (*string)(latest.ko.Status.ACKResourceMetadata.ARN),
		CurrentVersion:     latest.ko.Status.CurrentVersion,
		TargetKafkaVersion: desired.ko.Spec.KafkaVersion,
	}
	if desired.ko.Spec.ConfigurationInfo != nil {
		input.ConfigurationInfo = &svcsdktypes.ConfigurationInfo{
			Arn:      desired.ko.Spec.ConfigurationInfo.ARN,
			Revision: desired.ko.Spec.ConfigurationInfo.Revision,
		}
	}
	_, err = rm.sdkapi.UpdateClusterKafkaVersion(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "UpdateClusterKafkaVersion", err)
	if err != nil {
		return nil, err
	}
	message := "kafka is updating kafka version"
	ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)
	return desired, requeueAfterAsyncUpdate()
}

// updateMonitoring updates the monitoring settings for the kafka cluster,
// including enhanced monitoring level, logging info, and open monitoring
func (rm *resourceManager) updateMonitoring(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateMonitoring")
	defer func() { exit(err) }()

	input := &svcsdk.UpdateMonitoringInput{
		ClusterArn:     (*string)(latest.ko.Status.ACKResourceMetadata.ARN),
		CurrentVersion: latest.ko.Status.CurrentVersion,
	}
	if desired.ko.Spec.EnhancedMonitoring != nil {
		input.EnhancedMonitoring = svcsdktypes.EnhancedMonitoring(*desired.ko.Spec.EnhancedMonitoring)
	}
	if desired.ko.Spec.LoggingInfo != nil {
		li := &svcsdktypes.LoggingInfo{}
		if desired.ko.Spec.LoggingInfo.BrokerLogs != nil {
			bl := &svcsdktypes.BrokerLogs{}
			if desired.ko.Spec.LoggingInfo.BrokerLogs.CloudWatchLogs != nil {
				bl.CloudWatchLogs = &svcsdktypes.CloudWatchLogs{
					Enabled:  desired.ko.Spec.LoggingInfo.BrokerLogs.CloudWatchLogs.Enabled,
					LogGroup: desired.ko.Spec.LoggingInfo.BrokerLogs.CloudWatchLogs.LogGroup,
				}
			}
			if desired.ko.Spec.LoggingInfo.BrokerLogs.Firehose != nil {
				bl.Firehose = &svcsdktypes.Firehose{
					Enabled:        desired.ko.Spec.LoggingInfo.BrokerLogs.Firehose.Enabled,
					DeliveryStream: desired.ko.Spec.LoggingInfo.BrokerLogs.Firehose.DeliveryStream,
				}
			}
			if desired.ko.Spec.LoggingInfo.BrokerLogs.S3 != nil {
				bl.S3 = &svcsdktypes.S3{
					Enabled: desired.ko.Spec.LoggingInfo.BrokerLogs.S3.Enabled,
					Bucket:  desired.ko.Spec.LoggingInfo.BrokerLogs.S3.Bucket,
					Prefix:  desired.ko.Spec.LoggingInfo.BrokerLogs.S3.Prefix,
				}
			}
			li.BrokerLogs = bl
		}
		if desired.ko.Spec.LoggingInfo.AuthorizerLogs != nil {
			al := &svcsdktypes.AuthorizerLogs{}
			if desired.ko.Spec.LoggingInfo.AuthorizerLogs.CloudWatchLogs != nil {
				al.CloudWatchLogs = &svcsdktypes.CloudWatchLogs{
					Enabled:  desired.ko.Spec.LoggingInfo.AuthorizerLogs.CloudWatchLogs.Enabled,
					LogGroup: desired.ko.Spec.LoggingInfo.AuthorizerLogs.CloudWatchLogs.LogGroup,
				}
			}
			if desired.ko.Spec.LoggingInfo.AuthorizerLogs.Firehose != nil {
				al.Firehose = &svcsdktypes.Firehose{
					Enabled:        desired.ko.Spec.LoggingInfo.AuthorizerLogs.Firehose.Enabled,
					DeliveryStream: desired.ko.Spec.LoggingInfo.AuthorizerLogs.Firehose.DeliveryStream,
				}
			}
			if desired.ko.Spec.LoggingInfo.AuthorizerLogs.S3 != nil {
				al.S3 = &svcsdktypes.S3{
					Enabled: desired.ko.Spec.LoggingInfo.AuthorizerLogs.S3.Enabled,
					Bucket:  desired.ko.Spec.LoggingInfo.AuthorizerLogs.S3.Bucket,
					Prefix:  desired.ko.Spec.LoggingInfo.AuthorizerLogs.S3.Prefix,
				}
			}
			li.AuthorizerLogs = al
		}
		// MSK's LoggingInfo requires BrokerLogs. When the user configures only
		// authorizerLogs (no brokerLogs), send an explicit all-disabled
		// BrokerLogs block so UpdateMonitoring satisfies the required member.
		if li.BrokerLogs == nil {
			li.BrokerLogs = &svcsdktypes.BrokerLogs{
				CloudWatchLogs: &svcsdktypes.CloudWatchLogs{
					Enabled: aws.Bool(false),
				},
			}
		}
		input.LoggingInfo = li
	}
	if desired.ko.Spec.OpenMonitoring != nil {
		om := &svcsdktypes.OpenMonitoringInfo{}
		if desired.ko.Spec.OpenMonitoring.Prometheus != nil {
			p := &svcsdktypes.PrometheusInfo{}
			if desired.ko.Spec.OpenMonitoring.Prometheus.JmxExporter != nil {
				p.JmxExporter = &svcsdktypes.JmxExporterInfo{
					EnabledInBroker: desired.ko.Spec.OpenMonitoring.Prometheus.JmxExporter.EnabledInBroker,
				}
			}
			if desired.ko.Spec.OpenMonitoring.Prometheus.NodeExporter != nil {
				p.NodeExporter = &svcsdktypes.NodeExporterInfo{
					EnabledInBroker: desired.ko.Spec.OpenMonitoring.Prometheus.NodeExporter.EnabledInBroker,
				}
			}
			om.Prometheus = p
		}
		input.OpenMonitoring = om
	}
	_, err = rm.sdkapi.UpdateMonitoring(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "UpdateMonitoring", err)
	if err != nil {
		return nil, err
	}
	message := "kafka is updating monitoring"
	ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)
	return desired, requeueAfterAsyncUpdate()
}

// updateBrokerStorate updates the volumeSize of the
// kafka cluster broker storage
func (rm *resourceManager) updateBrokerStorage(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateBrokerStorage")
	defer func() { exit(err) }()

	_, err = rm.sdkapi.UpdateBrokerStorage(ctx, &svcsdk.UpdateBrokerStorageInput{
		ClusterArn:     (*string)(latest.ko.Status.ACKResourceMetadata.ARN),
		CurrentVersion: latest.ko.Status.CurrentVersion,
		TargetBrokerEBSVolumeInfo: []svcsdktypes.BrokerEBSVolumeInfo{
			{
				KafkaBrokerNodeId: aws.String("ALL"),
				VolumeSizeGB:      int32OrNil(desired.ko.Spec.BrokerNodeGroupInfo.StorageInfo.EBSStorageInfo.VolumeSize),
			},
		},
	})
	rm.metrics.RecordAPICall("UPDATE", "UpdateBrokerStorage", err)
	if err != nil {
		return nil, err
	}
	message := "kafka is updating broker storage"
	ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)
	return desired, requeueAfterAsyncUpdate()
}

// updateStorageMode updates the storage mode of the kafka cluster.
func (rm *resourceManager) updateStorageMode(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateStorageMode")
	defer func() { exit(err) }()

	input := &svcsdk.UpdateStorageInput{
		ClusterArn:     (*string)(latest.ko.Status.ACKResourceMetadata.ARN),
		CurrentVersion: latest.ko.Status.CurrentVersion,
	}
	if desired.ko.Spec.StorageMode != nil {
		input.StorageMode = svcsdktypes.StorageMode(*desired.ko.Spec.StorageMode)
	}

	_, err = rm.sdkapi.UpdateStorage(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "UpdateStorage", err)
	if err != nil {
		return nil, err
	}
	message := "kafka is updating storage mode"
	ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)
	return desired, requeueAfterAsyncUpdate()
}

// updateClientAuthentication updates the kafka cluster
// authentication settings
func (rm *resourceManager) updateClientAuthentication(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updatedRes *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.updateClientAuthentication")
	defer func() { exit(err) }()

	input := &svcsdk.UpdateSecurityInput{}
	if latest.ko.Status.CurrentVersion != nil {
		input.CurrentVersion = desired.ko.Status.CurrentVersion
	}
	if latest.ko.Status.ACKResourceMetadata.ARN != nil {
		input.ClusterArn = (*string)(desired.ko.Status.ACKResourceMetadata.ARN)
	}
	if desired.ko.Spec.ClientAuthentication != nil {
		f0 := &svcsdktypes.ClientAuthentication{}
		if desired.ko.Spec.ClientAuthentication.SASL != nil {
			f0f0 := &svcsdktypes.Sasl{}
			if desired.ko.Spec.ClientAuthentication.SASL.IAM != nil &&
				desired.ko.Spec.ClientAuthentication.SASL.IAM.Enabled != nil {
				f0f0f0 := &svcsdktypes.Iam{
					Enabled: desired.ko.Spec.ClientAuthentication.SASL.IAM.Enabled,
				}
				f0f0.Iam = f0f0f0
			}
			if desired.ko.Spec.ClientAuthentication.SASL.SCRAM != nil &&
				desired.ko.Spec.ClientAuthentication.SASL.SCRAM.Enabled != nil {
				f0f0f1 := &svcsdktypes.Scram{
					Enabled: desired.ko.Spec.ClientAuthentication.SASL.SCRAM.Enabled,
				}
				f0f0.Scram = f0f0f1
			}
			f0.Sasl = f0f0
		}
		if desired.ko.Spec.ClientAuthentication.TLS != nil {
			f0f1 := &svcsdktypes.Tls{}
			if desired.ko.Spec.ClientAuthentication.TLS.CertificateAuthorityARNList != nil {
				f0f1.CertificateAuthorityArnList = aws.ToStringSlice(desired.ko.Spec.ClientAuthentication.TLS.CertificateAuthorityARNList)
			}
			if desired.ko.Spec.ClientAuthentication.TLS.Enabled != nil {
				f0f1.Enabled = desired.ko.Spec.ClientAuthentication.TLS.Enabled
			}
			f0.Tls = f0f1
		}
		if desired.ko.Spec.ClientAuthentication.Unauthenticated != nil &&
			desired.ko.Spec.ClientAuthentication.Unauthenticated.Enabled != nil {
			f0.Unauthenticated = &svcsdktypes.Unauthenticated{
				Enabled: desired.ko.Spec.ClientAuthentication.Unauthenticated.Enabled,
			}
		}
		input.ClientAuthentication = f0
	}

	_, err = rm.sdkapi.UpdateSecurity(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "UpdateSecurity", err)
	if err != nil {
		return nil, err
	}
	message := "kafka is updating the client authentication"
	ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)

	return desired, err
}

// syncAssociatedScramSecrets examines the Secret ARNs in the supplied Cluster
// and calls the ListScramSecrets, BatchAssociateScramSecrets and
// BatchDisassciateScramSecret APIs to ensure that the set of assciacted secrets stays in
// sync with the Cluster.Spec.AssociatedScramSecrets field, which is a list of strings
// containing Secret ARNs.
func (rm *resourceManager) syncAssociatedScramSecrets(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.syncAssociatedScramSecrets")
	defer func() { exit(err) }()
	toAdd := []*string{}
	toDelete := []*string{}

	existingPolicies := latest.ko.Spec.AssociatedSCRAMSecrets

	for _, p := range desired.ko.Spec.AssociatedSCRAMSecrets {
		if !ackutil.InStringPs(*p, existingPolicies) {
			toAdd = append(toAdd, p)
		}
	}

	for _, p := range existingPolicies {
		if !ackutil.InStringPs(*p, desired.ko.Spec.AssociatedSCRAMSecrets) {
			toDelete = append(toDelete, p)
		}
	}

	if len(toAdd) > 0 {
		rlog.Debug("associate scram secrets to cluster", "secret_arn", toAdd)
		if err = rm.batchAssociateScramSecret(ctx, desired, toAdd); err != nil {
			return err
		}
	}

	if len(toDelete) > 0 {
		rlog.Debug("disassociate scram secrets from cluster", "secret_arn", toDelete)
		if err = rm.batchDisassociateScramSecret(ctx, desired, toDelete); err != nil {
			return err
		}
	}

	// Set synced condition to True after successful update
	ackcondition.SetSynced(desired, corev1.ConditionFalse, nil, nil)

	return nil
}

// getAssociatedScramSecrets returns the list of scram secrets currently
// associated with the Cluster
func (rm *resourceManager) getAssociatedScramSecrets(
	ctx context.Context,
	r *resource,
) ([]*string, error) {
	var err error
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.getAssociatedScramSecrets")
	defer func() { exit(err) }()

	input := &svcsdk.ListScramSecretsInput{}
	input.ClusterArn = (*string)(r.ko.Status.ACKResourceMetadata.ARN)
	res := []*string{}

	paginator := svcsdk.NewListScramSecretsPaginator(rm.sdkapi, input)
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		if page == nil {
			continue
		}
		// Convert []string to []*string
		for _, arn := range page.SecretArnList {
			arnCopy := arn
			res = append(res, &arnCopy)
		}
	}
	rm.metrics.RecordAPICall("READ_MANY", "ListScramSecrets", err)
	return res, err
}

// unprocessedSecrets is an error returned by the
// BatchAssociateScramSecret or Disassociate. It represents the
// secretArns that could not be associated and the reason
type unprocessedSecrets struct {
	errorCodes    []string
	errorMessages []string
	secretArns    []string
}

// Error implementation of unprocessedSecrets loops over the errorCodes
// errorMessages, and failedSecretArns
func (us unprocessedSecrets) Error() string {
	// I don't see a case where the lengths will differ
	// getting the minimum just in case, so we can avoid
	// an index out of bounds
	lenErrs := min(len(us.errorCodes), len(us.errorMessages), len(us.secretArns))
	errorMessage := ""
	for i := range lenErrs {
		errorMessage += fmt.Sprintf("ErrorCode: %s, ErrorMessage %s, SecretArn: %s\n", us.errorCodes[i], us.errorMessages[i], us.secretArns[i])
	}
	return errorMessage
}

// batchAssociateScramSecret associates the supplied scram secrets to the supplied Cluster
// resource
func (rm *resourceManager) batchAssociateScramSecret(
	ctx context.Context,
	r *resource,
	secretARNs []*string,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.associateScramSecret")
	defer func() { exit(err) }()

	input := &svcsdk.BatchAssociateScramSecretInput{}
	input.ClusterArn = (*string)(r.ko.Status.ACKResourceMetadata.ARN)
	input.SecretArnList = aws.ToStringSlice(secretARNs)
	resp, err := rm.sdkapi.BatchAssociateScramSecret(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "BatchAssociateScramSecret", err)
	if err != nil {
		return err
	}

	if len(resp.UnprocessedScramSecrets) > 0 {
		unprocessedSecrets := unprocessedSecrets{}
		for _, uss := range resp.UnprocessedScramSecrets {
			unprocessedSecrets.errorCodes = append(unprocessedSecrets.errorCodes, aws.ToString(uss.ErrorCode))
			unprocessedSecrets.errorMessages = append(unprocessedSecrets.errorMessages, aws.ToString(uss.ErrorMessage))
			unprocessedSecrets.secretArns = append(unprocessedSecrets.secretArns, aws.ToString(uss.SecretArn))
		}

		return ackerr.NewTerminalError(unprocessedSecrets)
	}

	return err
}

// batchDisassociateScramSecret disassociates the supplied scram secrets from the supplied
// Cluster resource
func (rm *resourceManager) batchDisassociateScramSecret(
	ctx context.Context,
	r *resource,
	secretARNs []*string,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.disassociateScramSecret")
	defer func() { exit(err) }()

	input := &svcsdk.BatchDisassociateScramSecretInput{}
	input.ClusterArn = (*string)(r.ko.Status.ACKResourceMetadata.ARN)
	// Convert []*string to []string
	unrefSecrets := make([]string, len(secretARNs))
	for i, s := range secretARNs {
		unrefSecrets[i] = *s
	}
	input.SecretArnList = unrefSecrets
	resp, err := rm.sdkapi.BatchDisassociateScramSecret(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "BatchDisassociateScramSecret", err)

	if len(resp.UnprocessedScramSecrets) > 0 {
		unprocessedSecrets := unprocessedSecrets{}
		for _, uss := range resp.UnprocessedScramSecrets {
			unprocessedSecrets.errorCodes = append(unprocessedSecrets.errorCodes, aws.ToString(uss.ErrorCode))
			unprocessedSecrets.errorMessages = append(unprocessedSecrets.errorCodes, aws.ToString(uss.ErrorMessage))
			unprocessedSecrets.secretArns = append(unprocessedSecrets.errorCodes, aws.ToString(uss.SecretArn))
		}

		return ackerr.NewTerminalError(unprocessedSecrets)
	}

	return err
}

// setResourceDefaults queries the MSK Cluster for the current state of the
// fields that are not returned by the ReadOne or List APIs.
func (rm *resourceManager) setResourceAdditionalFields(ctx context.Context, r *svcapitypes.Cluster) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.setResourceAdditionalFields")
	defer func() { exit(err) }()

	err = rm.setBootstrapBrokerStringInformations(ctx, r)
	if err != nil {
		return err
	}

	return nil
}

// setBootstrapBrokerStringInformations sets the bootstrapBrokerString
// information status fields.
func (rm *resourceManager) setBootstrapBrokerStringInformations(ctx context.Context, r *svcapitypes.Cluster) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.setBootstrapBrokerStringInformations")
	defer func() { exit(err) }()

	var output *svcsdk.GetBootstrapBrokersOutput
	output, err = rm.sdkapi.GetBootstrapBrokers(
		ctx,
		&svcsdk.GetBootstrapBrokersInput{
			ClusterArn: (*string)(r.Status.ACKResourceMetadata.ARN),
		},
	)
	rm.metrics.RecordAPICall("GET", "GetBootstrapBrokers", err)
	if err != nil {
		return err
	}

	r.Status.BootstrapBrokerString = output.BootstrapBrokerString
	r.Status.BootstrapBrokerStringPublicSASLIAM = output.BootstrapBrokerStringPublicSaslIam
	r.Status.BootstrapBrokerStringPublicSASLSCRAM = output.BootstrapBrokerStringPublicSaslScram
	r.Status.BootstrapBrokerStringPublicTLS = output.BootstrapBrokerStringPublicTls
	r.Status.BootstrapBrokerStringSASLIAM = output.BootstrapBrokerStringSaslIam
	r.Status.BootstrapBrokerStringSASLSCRAM = output.BootstrapBrokerStringSaslScram
	r.Status.BootstrapBrokerStringTLS = output.BootstrapBrokerStringTls
	r.Status.BootstrapBrokerStringVPCConnectivitySASLIAM = output.BootstrapBrokerStringVpcConnectivitySaslIam
	r.Status.BootstrapBrokerStringVPCConnectivitySASLSCRAM = output.BootstrapBrokerStringVpcConnectivitySaslScram
	r.Status.BootstrapBrokerStringVPCConnectivityTLS = output.BootstrapBrokerStringVpcConnectivityTls
	return nil
}

// setClusterPolicy fetches the cluster resource policy via GetClusterPolicy
// and sets ko.Spec.Policy accordingly. A NotFoundException means no policy is
// currently attached, in which case Spec.Policy is set to nil and the error is
// swallowed (it must not surface as a ReadOne 404 for the Cluster).
func (rm *resourceManager) setClusterPolicy(
	ctx context.Context,
	ko *svcapitypes.Cluster,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.setClusterPolicy")
	defer func() { exit(err) }()

	resp, err := rm.sdkapi.GetClusterPolicy(ctx, &svcsdk.GetClusterPolicyInput{
		ClusterArn: (*string)(ko.Status.ACKResourceMetadata.ARN),
	})
	rm.metrics.RecordAPICall("GET", "GetClusterPolicy", err)
	if err != nil {
		if isClusterPolicyNotFound(err) {
			ko.Spec.Policy = nil
			return nil
		}
		return err
	}
	ko.Spec.Policy = resp.Policy
	return nil
}

// isClusterPolicyNotFound returns true when the supplied error is a MSK
// NotFoundException, which GetClusterPolicy returns when no policy is attached.
func isClusterPolicyNotFound(err error) bool {
	if err == nil {
		return false
	}
	var awsErr smithy.APIError
	if errors.As(err, &awsErr) {
		return awsErr.ErrorCode() == "NotFoundException"
	}
	return false
}

// syncClusterPolicy reconciles the cluster resource policy with the desired
// state using the GetClusterPolicy/PutClusterPolicy/DeleteClusterPolicy side
// APIs. The policy version is fetched fresh via GetClusterPolicy immediately
// before the Put so the (policy-specific) CurrentVersion is threaded correctly.
// Note: the policy CurrentVersion is distinct from Status.CurrentVersion (the
// cluster version used by the UpdateBroker* APIs).
func (rm *resourceManager) syncClusterPolicy(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.syncClusterPolicy")
	defer func() { exit(err) }()

	clusterARN := (*string)(latest.ko.Status.ACKResourceMetadata.ARN)

	// Fetch the current policy and its version. A NotFoundException means no
	// policy currently exists, in which case the version is nil (required on
	// first creation).
	var currentVersion *string
	policyExists := false
	getResp, err := rm.sdkapi.GetClusterPolicy(ctx, &svcsdk.GetClusterPolicyInput{
		ClusterArn: clusterARN,
	})
	rm.metrics.RecordAPICall("GET", "GetClusterPolicy", err)
	if err != nil {
		if !isClusterPolicyNotFound(err) {
			return err
		}
	} else {
		currentVersion = getResp.CurrentVersion
		policyExists = getResp.Policy != nil
	}

	desiredPolicy := desired.ko.Spec.Policy
	if desiredPolicy != nil && strings.TrimSpace(*desiredPolicy) != "" {
		_, err = rm.sdkapi.PutClusterPolicy(ctx, &svcsdk.PutClusterPolicyInput{
			ClusterArn:     clusterARN,
			Policy:         desiredPolicy,
			CurrentVersion: currentVersion,
		})
		rm.metrics.RecordAPICall("UPDATE", "PutClusterPolicy", err)
		if err != nil {
			return err
		}
		message := "kafka is updating cluster policy"
		ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)
		return nil
	}

	// Desired policy is empty; delete any existing policy.
	if policyExists {
		_, err = rm.sdkapi.DeleteClusterPolicy(ctx, &svcsdk.DeleteClusterPolicyInput{
			ClusterArn: clusterARN,
		})
		rm.metrics.RecordAPICall("DELETE", "DeleteClusterPolicy", err)
		if err != nil {
			return err
		}
		message := "kafka is deleting cluster policy"
		ackcondition.SetSynced(desired, corev1.ConditionFalse, &message, nil)
	}
	return nil
}

// getAssociatedSCRAMSecretsManagedByAnnotation returns the value of the
// AssociatedSCRAMSecretsManagedByAnnotation annotation on the supplied Cluster,
// along with a boolean indicating whether the annotation is set.
func getAssociatedSCRAMSecretsManagedByAnnotation(cluster *svcapitypes.Cluster) (string, bool) {
	if cluster == nil || len(cluster.Annotations) == 0 {
		return "", false
	}
	managedBy, ok := cluster.Annotations[svcapitypes.AssociatedSCRAMSecretsManagedByAnnotation]
	return managedBy, ok
}

// isSCRAMSecretsManagedExternally returns true only when the
// AssociatedSCRAMSecretsManagedByAnnotation annotation is set to the external
// value, indicating that the controller must fully ignore the
// spec.associatedSCRAMSecrets field (it neither associates nor disassociates
// any SCRAM secret).
func isSCRAMSecretsManagedExternally(cluster *svcapitypes.Cluster) bool {
	managedBy, ok := getAssociatedSCRAMSecretsManagedByAnnotation(cluster)
	if !ok {
		return false
	}
	return managedBy == svcapitypes.AssociatedSCRAMSecretsManagedByExternal
}

func customPreCompare(_ *ackcompare.Delta, a, b *resource) {
	// Set MSK defaults
	if a.ko.Spec.BrokerNodeGroupInfo == nil {
		a.ko.Spec.BrokerNodeGroupInfo = b.ko.Spec.BrokerNodeGroupInfo
	}
	if a.ko.Spec.BrokerNodeGroupInfo.BrokerAZDistribution == nil {
		a.ko.Spec.BrokerNodeGroupInfo.BrokerAZDistribution = aws.String(string(svcsdktypes.BrokerAZDistributionDefault))
	}
	if a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo == nil && b.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo != nil {
		a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo = b.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo
	}
	if a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo != nil {
		if a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess == nil && b.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess != nil {
			a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess = b.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess
		}
		// PublicAccess may still be nil here when neither the desired spec nor the
		// observed resource set it (e.g. a VPC-connectivity cluster that only
		// configures vpcConnectivity). Only default Type when the block exists.
		if a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess != nil &&
			a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess.Type == nil {
			a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.PublicAccess.Type = aws.String("DISABLED")
		}
		if a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.NetworkType == nil && b.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.NetworkType != nil {
			a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.NetworkType = b.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.NetworkType
		}
		// MSK's DescribeCluster API returns VpcConnectivity with explicit
		// {enabled: false} structs when VPC connectivity auth is disabled, while
		// users typically omit the block (nil). Normalize to prevent spurious
		// diffs. A genuine enabled:true still produces a delta so the
		// UpdateConnectivity enable path fires after the cluster is ACTIVE.
		if b.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo != nil {
			aVPC := a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.VPCConnectivity
			bVPC := b.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.VPCConnectivity
			if aVPC == nil {
				a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.VPCConnectivity = bVPC
			} else if bVPC == nil && vpcConnectivityDisabled(aVPC) {
				a.ko.Spec.BrokerNodeGroupInfo.ConnectivityInfo.VPCConnectivity = nil
			}
		}
	}
	if a.ko.Spec.BrokerNodeGroupInfo.SecurityGroups == nil {
		a.ko.Spec.BrokerNodeGroupInfo.SecurityGroups = b.ko.Spec.BrokerNodeGroupInfo.SecurityGroups
	}
	if a.ko.Spec.BrokerNodeGroupInfo.StorageInfo == nil {
		a.ko.Spec.BrokerNodeGroupInfo.StorageInfo = b.ko.Spec.BrokerNodeGroupInfo.StorageInfo
	}
	if a.ko.Spec.BrokerNodeGroupInfo.StorageInfo != nil {
		if a.ko.Spec.BrokerNodeGroupInfo.StorageInfo.EBSStorageInfo == nil {
			a.ko.Spec.BrokerNodeGroupInfo.StorageInfo.EBSStorageInfo = b.ko.Spec.BrokerNodeGroupInfo.StorageInfo.EBSStorageInfo
		}
		if a.ko.Spec.BrokerNodeGroupInfo.StorageInfo.EBSStorageInfo.VolumeSize == nil {
			a.ko.Spec.BrokerNodeGroupInfo.StorageInfo.EBSStorageInfo.VolumeSize = b.ko.Spec.BrokerNodeGroupInfo.StorageInfo.EBSStorageInfo.VolumeSize
		}
	}

	if a.ko.Spec.ClientAuthentication == nil {
		a.ko.Spec.ClientAuthentication = b.ko.Spec.ClientAuthentication
	}
	if a.ko.Spec.ConfigurationInfo == nil {
		a.ko.Spec.ConfigurationInfo = b.ko.Spec.ConfigurationInfo
	}
	if a.ko.Spec.EncryptionInfo == nil {
		a.ko.Spec.EncryptionInfo = b.ko.Spec.EncryptionInfo
	}
	// MSK's DescribeCluster API returns LoggingInfo with explicit
	// {enabled: false} structs for disabled logging targets, while users
	// typically omit them (nil). Normalize to prevent spurious diffs.
	if a.ko.Spec.LoggingInfo == nil {
		a.ko.Spec.LoggingInfo = b.ko.Spec.LoggingInfo
	} else if b.ko.Spec.LoggingInfo == nil && loggingDisabled(a.ko.Spec.LoggingInfo) {
		// AWS returned all targets disabled, semantically identical to user's nil.
		a.ko.Spec.LoggingInfo = nil
	} else if a.ko.Spec.LoggingInfo != nil && b.ko.Spec.LoggingInfo != nil {
		// When the user configures only authorizerLogs, the controller sends
		// an all-disabled BrokerLogs block on the wire (MSK requires it), so
		// DescribeCluster returns a disabled BrokerLogs the user never set.
		// Adopt the observed value so it is not read as a spurious diff that
		// would re-trigger UpdateMonitoring on every reconcile.
		if a.ko.Spec.LoggingInfo.BrokerLogs == nil &&
			b.ko.Spec.LoggingInfo.BrokerLogs != nil &&
			!logsGroupEnabled(
				b.ko.Spec.LoggingInfo.BrokerLogs.CloudWatchLogs,
				b.ko.Spec.LoggingInfo.BrokerLogs.Firehose,
				b.ko.Spec.LoggingInfo.BrokerLogs.S3,
			) {
			a.ko.Spec.LoggingInfo.BrokerLogs = b.ko.Spec.LoggingInfo.BrokerLogs
		}
		if a.ko.Spec.LoggingInfo.BrokerLogs != nil && b.ko.Spec.LoggingInfo.BrokerLogs != nil {
			if a.ko.Spec.LoggingInfo.BrokerLogs.CloudWatchLogs == nil {
				a.ko.Spec.LoggingInfo.BrokerLogs.CloudWatchLogs = b.ko.Spec.LoggingInfo.BrokerLogs.CloudWatchLogs
			}
			if a.ko.Spec.LoggingInfo.BrokerLogs.Firehose == nil {
				a.ko.Spec.LoggingInfo.BrokerLogs.Firehose = b.ko.Spec.LoggingInfo.BrokerLogs.Firehose
			}
			if a.ko.Spec.LoggingInfo.BrokerLogs.S3 == nil {
				a.ko.Spec.LoggingInfo.BrokerLogs.S3 = b.ko.Spec.LoggingInfo.BrokerLogs.S3
			}
		}
		if a.ko.Spec.LoggingInfo.AuthorizerLogs != nil && b.ko.Spec.LoggingInfo.AuthorizerLogs != nil {
			if a.ko.Spec.LoggingInfo.AuthorizerLogs.CloudWatchLogs == nil {
				a.ko.Spec.LoggingInfo.AuthorizerLogs.CloudWatchLogs = b.ko.Spec.LoggingInfo.AuthorizerLogs.CloudWatchLogs
			}
			if a.ko.Spec.LoggingInfo.AuthorizerLogs.Firehose == nil {
				a.ko.Spec.LoggingInfo.AuthorizerLogs.Firehose = b.ko.Spec.LoggingInfo.AuthorizerLogs.Firehose
			}
			if a.ko.Spec.LoggingInfo.AuthorizerLogs.S3 == nil {
				a.ko.Spec.LoggingInfo.AuthorizerLogs.S3 = b.ko.Spec.LoggingInfo.AuthorizerLogs.S3
			}
		}
	}
	if a.ko.Spec.EnhancedMonitoring == nil {
		a.ko.Spec.EnhancedMonitoring = aws.String(string(svcsdktypes.EnhancedMonitoringDefault))
	}
	if a.ko.Spec.OpenMonitoring == nil {
		a.ko.Spec.OpenMonitoring = b.ko.Spec.OpenMonitoring
	}
	// Adopt the observed storage mode so an unset field is not read as a change.
	if a.ko.Spec.StorageMode == nil && b.ko.Spec.StorageMode != nil {
		a.ko.Spec.StorageMode = b.ko.Spec.StorageMode
	}
	if a.ko.Spec.Rebalancing == nil && b.ko.Spec.Rebalancing != nil {
		a.ko.Spec.Rebalancing = b.ko.Spec.Rebalancing
	}
}

// customPostCompare runs after the generated delta comparison. When the SCRAM
// secret associations are managed by an external entity, the controller must
// completely ignore the spec.associatedSCRAMSecrets field: it should neither
// associate nor disassociate any SCRAM secret. We remove any
// Spec.AssociatedSCRAMSecrets difference from the delta here (rather than
// mutating the desired spec in customPreCompare), so that the observed AWS
// value is never written back to the desired resource and therefore never
// persisted to the Kubernetes API server when an unrelated field is updated.
func customPostCompare(delta *ackcompare.Delta, a, b *resource) {
	if a == nil || !isSCRAMSecretsManagedExternally(a.ko) {
		return
	}
	if !delta.DifferentAt("Spec.AssociatedSCRAMSecrets") {
		return
	}
	newDiffs := make([]*ackcompare.Difference, 0, len(delta.Differences))
	for _, d := range delta.Differences {
		if !d.Path.Contains("Spec.AssociatedSCRAMSecrets") {
			newDiffs = append(newDiffs, d)
		}
	}
	delta.Differences = newDiffs
}

func loggingDisabled(li *svcapitypes.LoggingInfo) bool {
	if li == nil {
		return true
	}
	if bl := li.BrokerLogs; bl != nil && logsGroupEnabled(bl.CloudWatchLogs, bl.Firehose, bl.S3) {
		return false
	}
	if al := li.AuthorizerLogs; al != nil && logsGroupEnabled(al.CloudWatchLogs, al.Firehose, al.S3) {
		return false
	}
	return true
}

// logsGroupEnabled reports whether any destination in a LoggingInfo sub-block
// (BrokerLogs or AuthorizerLogs, which share the same CloudWatch/Firehose/S3
// shape) is explicitly enabled. The two blocks are structurally identical, so
// this helper is parameterized over the fields they have in common.
func logsGroupEnabled(cw *svcapitypes.CloudWatchLogs, fh *svcapitypes.Firehose, s3 *svcapitypes.S3) bool {
	if cw != nil && aws.ToBool(cw.Enabled) {
		return true
	}
	if fh != nil && aws.ToBool(fh.Enabled) {
		return true
	}
	if s3 != nil && aws.ToBool(s3.Enabled) {
		return true
	}
	return false
}

// vpcConnectivityDisabled returns true when every VPC connectivity auth scheme
// in the supplied VPCConnectivity is absent or explicitly disabled. This is
// semantically identical to a user omitting the vpcConnectivity block entirely.
func vpcConnectivityDisabled(vc *svcapitypes.VPCConnectivity) bool {
	if vc == nil || vc.ClientAuthentication == nil {
		return true
	}
	ca := vc.ClientAuthentication
	if ca.SASL != nil {
		if ca.SASL.IAM != nil && aws.ToBool(ca.SASL.IAM.Enabled) {
			return false
		}
		if ca.SASL.SCRAM != nil && aws.ToBool(ca.SASL.SCRAM.Enabled) {
			return false
		}
	}
	if ca.TLS != nil && aws.ToBool(ca.TLS.Enabled) {
		return false
	}
	return true
}

func int32OrNil(num *int64) *int32 {
	if num == nil {
		return nil
	}

	return aws.Int32(int32(*num))
}

// shouldLookupARN returns true when the supplied resource needs its ARN
// resolved from its name before a read can be attempted.
func (rm *resourceManager) shouldLookupARN(r *resource) bool {
	return adoption.ShouldLookupARN(r)
}

// getClusterARN looks up the ARN of the cluster named by the supplied
// resource's Spec.Name. MSK cluster ARNs embed a service-generated UUID
// (arn:aws:kafka:<region>:<account>:cluster/<name>/<uuid>-<n>), so they cannot
// be constructed from the name alone and must be read back from the API.
//
// Cluster names are unique within an account and region, so at most one
// cluster can match. Returns nil (without error) when no cluster matches,
// which callers translate into ackerr.NotFound.
func (rm *resourceManager) getClusterARN(
	ctx context.Context,
	r *resource,
) (arn *string, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.getClusterARN")
	defer func() { exit(err) }()

	// Spec.Name is required for create, but an adopted resource may be
	// identified solely by its ARN, in which case there is nothing to look up.
	if r.ko.Spec.Name == nil {
		return nil, nil
	}

	input := &svcsdk.ListClustersInput{
		ClusterNameFilter: r.ko.Spec.Name,
	}

	paginator := svcsdk.NewListClustersPaginator(rm.sdkapi, input)
	for paginator.HasMorePages() {
		resp, err := paginator.NextPage(ctx)
		rm.metrics.RecordAPICall("READ_MANY", "ListClusters", err)
		if err != nil {
			return nil, err
		}
		if arn := findClusterARNByName(resp.ClusterInfoList, *r.ko.Spec.Name); arn != nil {
			return arn, nil
		}
	}
	return nil, nil
}

// findClusterARNByName returns the ARN of the cluster named exactly name, or
// nil if the supplied page holds no such cluster.
func findClusterARNByName(
	clusters []svcsdktypes.ClusterInfo,
	name string,
) *string {
	for _, c := range clusters {
		// ClusterNameFilter is a prefix filter, so a filter of "abc" also
		// returns a cluster named "abcd". This exact-match check is what makes
		// the lookup correct.
		if c.ClusterName == nil || *c.ClusterName != name {
			continue
		}
		return c.ClusterArn
	}
	return nil
}
