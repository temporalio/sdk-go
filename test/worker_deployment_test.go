package test_test

import (
	"context"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func IsWorkerVersionOne(result string) bool {
	return strings.HasSuffix(result, "_v1")
}

func IsWorkerVersionTwo(result string) bool {
	return strings.HasSuffix(result, "_v2")
}

type WorkerDeploymentTestSuite struct {
	*require.Assertions
	suite.Suite
	ConfigAndClientSuiteBase
	historyCorpus *historyCorpusSuiteObserver
	workflows     *Workflows
	workflows2    *Workflows
	activities    *Activities
}

func TestWorkerDeploymentTestSuite(t *testing.T) {
	suite.Run(t, new(WorkerDeploymentTestSuite))
}

func (ts *WorkerDeploymentTestSuite) SetupSuite() {
	ts.configureHistoryCorpusSuite(ts.T, &ts.historyCorpus)
	ts.Assertions = require.New(ts.T())
	ts.workflows = &Workflows{}
	ts.activities = newActivities()
	ts.NoError(ts.InitConfigAndNamespace())
	ts.NoError(ts.InitClient())
}

func (ts *WorkerDeploymentTestSuite) TearDownSuite() {
	ts.Assertions = require.New(ts.T())
	ts.client.Close()
}

func (ts *WorkerDeploymentTestSuite) SetupTest() {
	ts.Assertions = require.New(ts.T())
	ts.taskQueueName = taskQueuePrefix + "-" + ts.T().Name()
	ts.historyCorpus.begin(ts.T())
}

func (ts *WorkerDeploymentTestSuite) TearDownTest() {
	ts.historyCorpus.finish(ts.T())
}

func (ts *WorkerDeploymentTestSuite) waitForWorkerDeployment(ctx context.Context, dHandle client.WorkerDeploymentHandle) {
	ts.Eventually(func() bool {
		_, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
		return err == nil
	}, 5*time.Second, 100*time.Millisecond)
}

func (ts *WorkerDeploymentTestSuite) waitForWorkerDeploymentVersion(
	ctx context.Context,
	dHandle client.WorkerDeploymentHandle,
	version worker.WorkerDeploymentVersion,
) {
	ts.Eventually(func() bool {
		d, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
		if err != nil {
			return false
		}
		for _, v := range d.Info.VersionSummaries {
			if v.Version == version {
				// The deployment can list a version before its version workflow is queryable.
				_, err = dHandle.DescribeVersion(ctx, client.WorkerDeploymentDescribeVersionOptions{
					BuildID: version.BuildID,
				})
				return err == nil
			}
		}
		return false
	}, 5*time.Second, 100*time.Millisecond)
}

func sameTaskQueues(a, b []client.WorkerDeploymentTaskQueueInfo) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}

	queues := make(map[client.WorkerDeploymentTaskQueueInfo]struct{}, len(a))
	for _, queue := range a {
		queues[queue] = struct{}{}
	}
	for _, queue := range b {
		if _, ok := queues[queue]; !ok {
			return false
		}
	}
	return true
}

func taskQueuesReady(queues []client.WorkerDeploymentTaskQueueInfo, name string) bool {
	expected := []client.WorkerDeploymentTaskQueueInfo{
		{Name: name, Type: client.TaskQueueTypeWorkflow},
		{Name: name, Type: client.TaskQueueTypeActivity},
	}

	return sameTaskQueues(queues, expected)
}

func TestSameTaskQueuesRequiresQueues(t *testing.T) {
	require.False(t, sameTaskQueues(nil, nil))
}

func TestTaskQueuesReadyRequiresBothTypes(t *testing.T) {
	require.False(t, taskQueuesReady([]client.WorkerDeploymentTaskQueueInfo{
		{Name: "task-queue", Type: client.TaskQueueTypeWorkflow},
	}, "task-queue"))
}

func (ts *WorkerDeploymentTestSuite) waitForWorkerDeploymentRoutingConfigPropagation(
	ctx context.Context,
	deploymentName string,
	expectedCurrentBuildID string,
	expectedRampingBuildID string,
) {
	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)
	ts.Eventually(func() bool {
		desc, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
		if err != nil {
			return false
		}
		if buildIDFromWorkerDeploymentVersion(desc.Info.RoutingConfig.CurrentVersion) != expectedCurrentBuildID {
			return false
		}
		if buildIDFromWorkerDeploymentVersion(desc.Info.RoutingConfig.RampingVersion) != expectedRampingBuildID {
			return false
		}
		return true
	}, 30*time.Second, 100*time.Millisecond)
}

func buildIDFromWorkerDeploymentVersion(version *worker.WorkerDeploymentVersion) string {
	if version == nil {
		return ""
	}
	return version.BuildID
}

func (ts *WorkerDeploymentTestSuite) waitForWorkflowRunning(ctx context.Context, handle client.WorkflowRun) {
	ts.Eventually(func() bool {
		describeResp, err := ts.client.DescribeWorkflowExecution(ctx, handle.GetID(), handle.GetRunID())
		ts.NoError(err)
		status := describeResp.WorkflowExecutionInfo.Status
		return enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING == status
	}, 5*time.Second, 100*time.Millisecond)
}

func (ts *WorkerDeploymentTestSuite) waitForWorkflowRunningOnVersion(ctx context.Context, handle client.WorkflowRun, expectedBuildID string) {
	ts.Eventually(func() bool {
		describeResp, err := ts.client.DescribeWorkflowExecution(ctx, handle.GetID(), handle.GetRunID())
		ts.NoError(err)
		if status := describeResp.WorkflowExecutionInfo.Status; status != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
			ts.T().Logf("workflow status: %v", status)
			return false
		}
		if describeResp.WorkflowExecutionInfo.GetVersioningInfo().GetDeploymentVersion().GetBuildId() != expectedBuildID {
			ts.T().Logf("workflow version build id: %v", describeResp.WorkflowExecutionInfo.GetVersioningInfo().GetDeploymentVersion().GetBuildId())
			return false
		}
		return true
	}, 5*time.Second, 100*time.Millisecond)
}

func (ts *WorkerDeploymentTestSuite) waitForChildWorkflowRunningOnVersion(
	ctx context.Context,
	handle client.WorkflowRun,
	expectedBuildID string,
	waitForOverrideCleared bool,
) {
	ts.Eventually(func() bool {
		describeResp, err := ts.client.DescribeWorkflowExecution(ctx, handle.GetID(), handle.GetRunID())
		if err != nil {
			ts.T().Logf("describing child workflow: %v", err)
			return false
		}
		if status := describeResp.WorkflowExecutionInfo.Status; status != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
			ts.T().Logf("child workflow status: %v", status)
			return false
		}
		versioningInfo := describeResp.WorkflowExecutionInfo.GetVersioningInfo()
		if versioningInfo.GetDeploymentVersion().GetBuildId() != expectedBuildID {
			ts.T().Logf("child workflow version build id: %v", versioningInfo.GetDeploymentVersion().GetBuildId())
			return false
		}
		if waitForOverrideCleared && versioningInfo.GetVersioningOverride() != nil {
			ts.T().Log("child workflow versioning override has not cleared")
			return false
		}
		return true
	}, 5*time.Second, 100*time.Millisecond)
}

func (ts *WorkerDeploymentTestSuite) runChildWorkflowWithVersioningOverride(
	ctx context.Context,
	workflowID string,
	targetVersion worker.WorkerDeploymentVersion,
	overrideType childWorkflowVersioningOverride,
	parentOverride client.VersioningOverride,
) string {
	options := ts.startWorkflowOptions(workflowID)
	options.VersioningOverride = parentOverride
	handle, err := ts.client.ExecuteWorkflow(
		ctx,
		options,
		"ChildWorkflowWithVersioningOverride",
		targetVersion,
		overrideType,
	)
	ts.NoError(err)

	childHandle := ts.client.GetWorkflow(ctx, handle.GetID()+"-child", "")
	ts.waitForChildWorkflowRunningOnVersion(
		ctx,
		childHandle,
		targetVersion.BuildID,
		overrideType == childWorkflowVersioningOverrideOneTime,
	)

	ts.NoError(ts.client.SignalWorkflow(
		ctx,
		handle.GetID(),
		handle.GetRunID(),
		"start-child",
		nil,
	))

	var result string
	ts.NoError(handle.Get(ctx, &result))
	return result
}

func (ts *WorkerDeploymentTestSuite) waitForDrainage(ctx context.Context, dHandle client.WorkerDeploymentHandle, buildID string, target client.WorkerDeploymentVersionDrainageStatus) {
	ts.Eventually(func() bool {
		desc, err := dHandle.DescribeVersion(ctx, client.WorkerDeploymentDescribeVersionOptions{
			BuildID: buildID,
		})
		return err == nil && desc.Info.DrainageInfo != nil &&
			desc.Info.DrainageInfo.DrainageStatus == target
	}, 181*time.Second, 1000*time.Millisecond)
}

func (ts *WorkerDeploymentTestSuite) runWorkflowAndCheckV1(ctx context.Context, wfID string) bool {
	// start workflow1 with 1.0, WaitSignalToStartVersionedOne, auto-upgrade
	handle1, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(wfID), "WaitSignalToStartVersioned")
	ts.NoError(err)

	ts.NoError(ts.client.SignalWorkflow(ctx, handle1.GetID(), handle1.GetRunID(), "start-signal", "prefix"))
	// Wait for all wfs to finish
	var result string
	ts.NoError(handle1.Get(ctx, &result))

	return IsWorkerVersionOne(result)
}

func (ts *WorkerDeploymentTestSuite) TestBuildIDChangesOverWorkflowLifetime() {
	ts.exportHistory()
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "2.0",
	}

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	worker1.RegisterWorkflowWithOptions(ts.workflows.BuildIDWorkflow, workflow.RegisterOptions{
		Name:               "BuildIDWorkflow",
		VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})
	worker1.RegisterActivity(ts.activities)

	ts.NoError(worker1.Start())

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)

	response2, err := dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)

	// start workflow1 with 1.0, BuildIDWorkflow, auto-upgrade
	wfHandle, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions("evolving-wf-1"), "BuildIDWorkflow")
	ts.NoError(err)

	ts.waitForWorkflowRunning(ctx, wfHandle)

	// Query to see that the build ID is 1.0
	res, err := ts.client.QueryWorkflow(ctx, wfHandle.GetID(), wfHandle.GetRunID(), "get-last-build-id", nil)
	var lastBuildID string
	ts.NoError(err)
	ts.NoError(res.Get(&lastBuildID))
	ts.Equal("1.0", lastBuildID)

	// Make sure we've got to the activity
	ts.Eventually(func() bool {
		var didRun bool
		res, err := ts.client.QueryWorkflow(ctx, wfHandle.GetID(), wfHandle.GetRunID(), "activity-ran", nil)
		ts.NoError(err)
		ts.NoError(res.Get(&didRun))
		return didRun
	}, time.Second*10, time.Millisecond*100)

	ts.Eventually(func() bool {
		v1Description, err := dHandle.DescribeVersion(ctx, client.WorkerDeploymentDescribeVersionOptions{
			BuildID: v1.BuildID,
		})
		if err != nil {
			return false
		}

		return taskQueuesReady(v1Description.Info.TaskQueuesInfos, ts.taskQueueName)
	}, 5*time.Second, 100*time.Millisecond)

	worker1.Stop()

	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})
	worker2.RegisterWorkflowWithOptions(ts.workflows.BuildIDWorkflow, workflow.RegisterOptions{
		Name:               "BuildIDWorkflow",
		VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})
	worker2.RegisterActivity(ts.activities)

	ts.NoError(worker2.Start())
	defer worker2.Stop()

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v2)
	ts.Eventually(func() bool {
		v2Description, err := dHandle.DescribeVersion(ctx, client.WorkerDeploymentDescribeVersionOptions{
			BuildID: v2.BuildID,
		})
		return err == nil && taskQueuesReady(v2Description.Info.TaskQueuesInfos, ts.taskQueueName)
	}, 5*time.Second, 100*time.Millisecond)

	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: response2.ConflictToken,
	})
	ts.NoError(err)

	_, err = ts.client.WorkflowService().ResetStickyTaskQueue(ctx, &workflowservice.ResetStickyTaskQueueRequest{
		Namespace: ts.config.Namespace,
		Execution: &common.WorkflowExecution{
			WorkflowId: wfHandle.GetID(),
		},
	})
	ts.NoError(err)

	// The current task, with the new worker, should still be 1.0 since no new tasks have happened
	enval, err := ts.client.QueryWorkflow(ctx, wfHandle.GetID(), wfHandle.GetRunID(), "get-last-build-id", nil)
	ts.NoError(err)
	ts.NoError(enval.Get(&lastBuildID))
	ts.Equal("1.0", lastBuildID)

	// finish the workflow under 1.1
	ts.NoError(ts.client.SignalWorkflow(ctx, wfHandle.GetID(), wfHandle.GetRunID(), "finish", ""))
	ts.NoError(wfHandle.Get(ctx, nil))

	// Post completion it should have the value of the last task
	enval, err = ts.client.QueryWorkflow(ctx, wfHandle.GetID(), wfHandle.GetRunID(), "get-last-build-id", nil)
	ts.NoError(err)
	ts.NoError(enval.Get(&lastBuildID))
	ts.Equal("2.0", lastBuildID)
}

func (ts *WorkerDeploymentTestSuite) TestBuildIDWithSession() {
	ts.exportHistory()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}

	worker := worker.New(ts.client, ts.taskQueueName, worker.Options{
		EnableSessionWorker: true,
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})

	worker.RegisterWorkflowWithOptions(ts.workflows.BasicSession, workflow.RegisterOptions{
		Name:               "SessionBuildIDWorkflow",
		VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})

	activities2 := &Activities2{}
	result := &Activities{activities2: activities2}
	activities2.impl = result
	worker.RegisterActivityWithOptions(activities2, activity.RegisterOptions{Name: "Prefix_", DisableAlreadyRegisteredCheck: true})

	ts.NoError(worker.Start())
	defer worker.Stop()

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)

	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, "")

	// start workflow1 with 1.0, BasicSession, auto-upgrade
	wfHandle, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions("evolving-wf-1"), "SessionBuildIDWorkflow")
	ts.NoError(err)

	ts.NoError(wfHandle.Get(ctx, nil))
}

func (ts *WorkerDeploymentTestSuite) TestPinnedBehaviorThreeWorkers() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "2.0",
	}
	v3 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "3.0",
	}

	// Start three workers:
	// 1.0) AutoUpgrade, WaitSignalToStartVersionedOne
	// 2.0) Pinned, WaitSignalToStartVersionedOne
	// 3.0) Pinned (does not matter), WaitSignalToStartVersionedTwo
	//
	// Start three workflows:
	// 1) Should be AutoUpgrade, starts with WaitSignalToStartVersionedOne (1.0),
	//     and ends with WaitSignalToStartVersionedTwo (3.0)
	// 2) Should be pinned, starts with WaitSignalToStartVersionedOne (2.0),
	//     and ends with WaitSignalToStartVersionedOne (2.0)
	// 3) should be AutoUpgrade, starts/ends with WaitSignalToStartVersionedTwo (3.0)

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	worker1.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedOne, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})

	ts.NoError(worker1.Start())
	defer worker1.Stop()

	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})

	worker2.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedOne, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})

	ts.NoError(worker2.Start())
	defer worker2.Stop()

	worker3 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v3,
		},
	})

	worker3.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedTwo, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})

	ts.NoError(worker3.Start())
	defer worker3.Stop()
	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)

	response2, err := dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, "")

	// start workflow1 with 1.0, WaitSignalToStartVersionedOne, auto-upgrade
	handle1, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(deploymentName+"-1"), "WaitSignalToStartVersioned")
	ts.NoError(err)

	ts.waitForWorkflowRunningOnVersion(ctx, handle1, v1.BuildID)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v2)

	response3, err := dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: response2.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v2.BuildID, "")

	// start workflow2 with 2.0, WaitSignalToStartVersionedOne, pinned
	handle2, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(deploymentName+"-2"), "WaitSignalToStartVersioned")
	ts.NoError(err)

	ts.waitForWorkflowRunningOnVersion(ctx, handle2, v2.BuildID)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v3)

	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v3.BuildID,
		ConflictToken: response3.ConflictToken,
		Identity:      "client1",
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v3.BuildID, "")

	desc, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})

	ts.NoError(err)
	ts.Equal(deploymentName, desc.Info.Name)

	ts.Equal("client1", desc.Info.LastModifierIdentity)
	ts.Equal(v3, *desc.Info.RoutingConfig.CurrentVersion)
	ts.Nil(desc.Info.RoutingConfig.RampingVersion)
	ts.Equal(float32(0.0), desc.Info.RoutingConfig.RampingVersionPercentage)
	ts.Equal(3, len(desc.Info.VersionSummaries))
	sort.Slice(desc.Info.VersionSummaries, func(i, j int) bool {
		return desc.Info.VersionSummaries[i].Version.BuildID < desc.Info.VersionSummaries[j].Version.BuildID
	})
	ts.Equal(v1, desc.Info.VersionSummaries[0].Version)
	ts.Equal(client.WorkerDeploymentVersionDrainageStatus(client.WorkerDeploymentVersionDrainageStatusDraining), desc.Info.VersionSummaries[0].DrainageStatus)
	ts.Equal(v2, desc.Info.VersionSummaries[1].Version)
	ts.Equal(client.WorkerDeploymentVersionDrainageStatus(client.WorkerDeploymentVersionDrainageStatusDraining), desc.Info.VersionSummaries[0].DrainageStatus)
	ts.Equal(v3, desc.Info.VersionSummaries[2].Version)
	// current/ramping shows as unspecified
	ts.Equal(client.WorkerDeploymentVersionDrainageStatus(client.WorkerDeploymentVersionDrainageStatusUnspecified), desc.Info.VersionSummaries[2].DrainageStatus)

	// start workflow3 with 3.0, WaitSignalToStartVersionedTwo, auto-upgrade
	handle3, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(deploymentName+"-3"), "WaitSignalToStartVersioned")
	ts.NoError(err)

	ts.waitForWorkflowRunningOnVersion(ctx, handle3, v3.BuildID)

	// finish them all
	ts.NoError(ts.client.SignalWorkflow(ctx, handle1.GetID(), handle1.GetRunID(), "start-signal", "prefix"))
	ts.NoError(ts.client.SignalWorkflow(ctx, handle2.GetID(), handle2.GetRunID(), "start-signal", "prefix"))
	ts.NoError(ts.client.SignalWorkflow(ctx, handle3.GetID(), handle3.GetRunID(), "start-signal", "prefix"))

	// Wait for all wfs to finish
	var result string
	ts.NoError(handle1.Get(ctx, &result))
	//Auto-upgraded to 3.0
	ts.True(IsWorkerVersionTwo(result))

	ts.NoError(handle2.Get(ctx, &result))
	// Pinned to 2.0
	ts.True(IsWorkerVersionOne(result))

	ts.NoError(handle3.Get(ctx, &result))
	// AutoUpgrade to 3.0
	ts.True(IsWorkerVersionTwo(result))
}

func (ts *WorkerDeploymentTestSuite) TestPinnedOverrideInWorkflowOptions() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "2.0",
	}

	// Two workers:
	// 1) 1.0 with WaitSignalToStartVersionedOne (setCurrent)
	// 2) 2.0 with WaitSignalToStartVersionedTwo
	// Two workflows:
	// 1) started with "2.0" WorkflowOptions to override SetCurrent
	// 2) started with no options to use SetCurrent ("1.0")

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		Identity: "pinned-override-worker-" + v1.BuildID,
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	worker1.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedOne, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})
	worker1.RegisterWorkflowWithOptions(
		ts.workflows.ChildWorkflowWithVersioningOverride,
		workflow.RegisterOptions{
			Name:               "ChildWorkflowWithVersioningOverride",
			VersioningBehavior: workflow.VersioningBehaviorPinned,
		},
	)

	ts.NoError(worker1.Start())
	defer worker1.Stop()

	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		Identity: "pinned-override-worker-" + v2.BuildID,
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})

	worker2.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedTwo, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})

	ts.NoError(worker2.Start())
	defer worker2.Stop()

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)

	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)

	// Wait for v2 to appear in the deployment before starting a workflow pinned to it.
	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v2)

	// start workflow1 with 2.0, WaitSignalToStartVersionedTwo
	options := ts.startWorkflowOptions(deploymentName + "-1")
	options.VersioningOverride = &client.PinnedVersioningOverride{
		Version: v2,
	}
	// Retry until the pinned version is present in the task queue, since the
	// deployment version may be registered before the poller is visible to
	// the matching engine.
	var handle1 client.WorkflowRun
	ts.Eventually(func() bool {
		var startErr error
		handle1, startErr = ts.client.ExecuteWorkflow(ctx, options, "WaitSignalToStartVersioned")
		return startErr == nil
	}, 5*time.Second, 200*time.Millisecond)
	ts.Require().NotNil(handle1)
	defer func() {
		t := ts.T()
		if !t.Failed() {
			return
		}
		historyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		workflowID, runID := handle1.GetID(), handle1.GetRunID()
		t.Logf("Workflow history for workflow %s, run %s, pinned to build %s:", workflowID, runID, v2.BuildID)
		history := ts.client.GetWorkflowHistory(historyCtx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		for history.HasNext() {
			event, err := history.Next()
			if err != nil {
				t.Logf("Read workflow history: %v", err)
				return
			}
			t.Logf("%v", event)
		}
	}()

	// No override
	handle2, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions(deploymentName+"-2"), "WaitSignalToStartVersioned")
	ts.NoError(err)

	ts.NoError(ts.client.SignalWorkflow(ctx, handle1.GetID(), handle1.GetRunID(), "start-signal", "prefix"))
	ts.NoError(ts.client.SignalWorkflow(ctx, handle2.GetID(), handle2.GetRunID(), "start-signal", "prefix"))

	var result string
	ts.NoError(handle1.Get(ctx, &result))
	// Override with WorkflowOptions
	ts.True(IsWorkerVersionTwo(result))

	ts.NoError(handle2.Get(ctx, &result))
	// No Override
	ts.True(IsWorkerVersionOne(result))

	result = ts.runChildWorkflowWithVersioningOverride(
		ctx,
		"pinned-child-override-"+uuid.NewString(),
		v2,
		childWorkflowVersioningOverridePinned,
		nil,
	)
	ts.True(IsWorkerVersionTwo(result))

	describeResponse, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)
	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: describeResponse.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v2.BuildID, "")

	result = ts.runChildWorkflowWithVersioningOverride(
		ctx,
		"auto-upgrade-child-override-"+uuid.NewString(),
		v2,
		childWorkflowVersioningOverrideAutoUpgrade,
		&client.PinnedVersioningOverride{Version: v1},
	)
	ts.True(IsWorkerVersionTwo(result))
}

func (ts *WorkerDeploymentTestSuite) TestOneTimeOverrideInWorkflowOptions() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "2.0",
	}

	// Two workers:
	// 1) 1.0 with WaitSignalToStartVersionedOne (setCurrent)
	// 2) 2.0 with WaitSignalToStartVersionedTwo (one-time override target)
	// The one-time override should route the first WFT to 2.0, then clear.
	// Since 2.0 reports AutoUpgrade behavior and current remains 1.0, the
	// signal WFT should follow normal routing back to 1.0.

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	worker1.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedOne, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})
	worker1.RegisterWorkflowWithOptions(
		ts.workflows.ChildWorkflowWithVersioningOverride,
		workflow.RegisterOptions{
			Name:               "ChildWorkflowWithVersioningOverride",
			VersioningBehavior: workflow.VersioningBehaviorPinned,
		},
	)

	ts.NoError(worker1.Start())
	defer worker1.Stop()

	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})

	worker2.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedTwo, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})

	ts.NoError(worker2.Start())
	defer worker2.Stop()

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)

	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, "")

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v2)

	options := ts.startWorkflowOptions("one-time-override")
	options.VersioningOverride = &client.OneTimeVersioningOverride{
		TargetVersion: v2,
	}

	var handle client.WorkflowRun
	ts.Eventually(func() bool {
		var startErr error
		handle, startErr = ts.client.ExecuteWorkflow(ctx, options, "WaitSignalToStartVersioned")
		return startErr == nil
	}, 5*time.Second, 200*time.Millisecond)
	ts.Require().NotNil(handle)

	ts.Eventually(func() bool {
		describeResp, err := ts.client.DescribeWorkflowExecution(ctx, handle.GetID(), handle.GetRunID())
		ts.NoError(err)
		return describeResp.WorkflowExecutionInfo.GetVersioningInfo().GetDeploymentVersion().GetBuildId() == v2.BuildID &&
			describeResp.WorkflowExecutionInfo.GetVersioningInfo().GetVersioningOverride() == nil
	}, 5*time.Second, 100*time.Millisecond)

	ts.NoError(ts.client.SignalWorkflow(ctx, handle.GetID(), handle.GetRunID(), "start-signal", "prefix"))

	var result string
	ts.NoError(handle.Get(ctx, &result))
	ts.True(IsWorkerVersionOne(result))

	result = ts.runChildWorkflowWithVersioningOverride(
		ctx,
		"one-time-child-override-"+uuid.NewString(),
		v2,
		childWorkflowVersioningOverrideOneTime,
		nil,
	)
	ts.True(IsWorkerVersionOne(result))
}

func (ts *WorkerDeploymentTestSuite) TestUpdateWorkflowExecutionOptions() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "2.0",
	}

	// Two workers:
	// 1) 1.0 with WaitSignalToStartVersionedOne (setCurrent)
	// 2) 2.0 with WaitSignalToStartVersionedTwo
	// Four workflows:
	// 1) started with "1.0", manual override to "2.0", finish "2.0"
	// 2) started with "1.0", manual override to "2.0", remove override, finish "1.0"
	// 3) started with "1.0", no override, finishes with "1.0" unaffected
	// 4) started with "1.0", manual override to auto-upgrade, finishes with "2.0"

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	worker1.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedOne, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})

	ts.NoError(worker1.Start())
	defer worker1.Stop()

	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})

	worker2.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedTwo, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})

	ts.NoError(worker2.Start())
	defer worker2.Stop()
	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)

	response2, err := dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, "")

	handle1, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions("1"), "WaitSignalToStartVersioned")
	ts.NoError(err)

	ts.waitForWorkflowRunningOnVersion(ctx, handle1, v1.BuildID)

	handle2, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions("2"), "WaitSignalToStartVersioned")
	ts.NoError(err)

	ts.waitForWorkflowRunningOnVersion(ctx, handle2, v1.BuildID)

	handle3, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions("3"), "WaitSignalToStartVersioned")
	ts.NoError(err)
	ts.waitForWorkflowRunningOnVersion(ctx, handle3, v1.BuildID)

	handle4, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions("4"), "WaitSignalToStartVersioned")
	ts.NoError(err)

	ts.waitForWorkflowRunningOnVersion(ctx, handle4, v1.BuildID)

	// Wait for v2 to appear in the deployment before pinning a workflow to it.
	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v2)

	v2Override := client.PinnedVersioningOverride{Version: v2}

	// Retry until the pinned version is present in the task queue, since the
	// deployment version may be registered before the poller is visible to
	// the matching engine.
	var options client.WorkflowExecutionOptions
	ts.Eventually(func() bool {
		var updateErr error
		options, updateErr = ts.client.UpdateWorkflowExecutionOptions(ctx, client.UpdateWorkflowExecutionOptionsRequest{
			WorkflowId: handle1.GetID(),
			RunId:      handle1.GetRunID(),
			WorkflowExecutionOptionsChanges: client.WorkflowExecutionOptionsChanges{
				VersioningOverride: &client.VersioningOverrideChange{Value: &v2Override},
			},
		})
		return updateErr == nil
	}, 5*time.Second, 200*time.Millisecond)
	ts.Equal(options.VersioningOverride, &v2Override)

	// Add and remove override to handle2
	options, err = ts.client.UpdateWorkflowExecutionOptions(ctx, client.UpdateWorkflowExecutionOptionsRequest{
		WorkflowId: handle2.GetID(),
		RunId:      handle2.GetRunID(),
		WorkflowExecutionOptionsChanges: client.WorkflowExecutionOptionsChanges{
			VersioningOverride: &client.VersioningOverrideChange{Value: &v2Override},
		},
	})
	ts.NoError(err)
	ts.Equal(options.VersioningOverride, &v2Override)

	// Now delete it
	options, err = ts.client.UpdateWorkflowExecutionOptions(ctx, client.UpdateWorkflowExecutionOptionsRequest{
		WorkflowId: handle2.GetID(),
		RunId:      handle2.GetRunID(),
		WorkflowExecutionOptionsChanges: client.WorkflowExecutionOptionsChanges{
			VersioningOverride: &client.VersioningOverrideChange{Value: nil},
		},
	})
	ts.NoError(err)
	ts.Nil(options.VersioningOverride)

	// Add autoUpgrade to handle4
	options, err = ts.client.UpdateWorkflowExecutionOptions(ctx, client.UpdateWorkflowExecutionOptionsRequest{
		WorkflowId: handle4.GetID(),
		RunId:      handle4.GetRunID(),
		WorkflowExecutionOptionsChanges: client.WorkflowExecutionOptionsChanges{
			VersioningOverride: &client.VersioningOverrideChange{
				Value: &client.AutoUpgradeVersioningOverride{}},
		},
	})
	ts.NoError(err)
	ts.Equal(options.VersioningOverride, &client.AutoUpgradeVersioningOverride{})

	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: response2.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v2.BuildID, "")

	ts.NoError(ts.client.SignalWorkflow(ctx, handle1.GetID(), handle1.GetRunID(), "start-signal", "prefix"))
	ts.NoError(ts.client.SignalWorkflow(ctx, handle2.GetID(), handle2.GetRunID(), "start-signal", "prefix"))
	ts.NoError(ts.client.SignalWorkflow(ctx, handle3.GetID(), handle3.GetRunID(), "start-signal", "prefix"))
	ts.NoError(ts.client.SignalWorkflow(ctx, handle4.GetID(), handle4.GetRunID(), "start-signal", "prefix"))

	// Wait for all wfs to finish
	var result string
	ts.NoError(handle1.Get(ctx, &result))
	// override
	ts.True(IsWorkerVersionTwo(result))

	ts.NoError(handle2.Get(ctx, &result))
	// override deleted
	ts.True(IsWorkerVersionOne(result))

	ts.NoError(handle3.Get(ctx, &result))
	// no override
	ts.True(IsWorkerVersionOne(result))

	ts.NoError(handle4.Get(ctx, &result))
	// override + autoUpgrade
	ts.True(IsWorkerVersionTwo(result))
}

func (ts *WorkerDeploymentTestSuite) TestListDeployments() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	uuid := uuid.NewString()
	deploymentName1 := uuid + "-deploy-test1"
	deploymentName2 := uuid + "-deploy-test2"
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName1,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName2,
		BuildID:        "2.0",
	}
	v3 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName2,
		BuildID:        "3.0",
	}

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	ts.NoError(worker1.Start())
	defer worker1.Stop()

	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})
	ts.NoError(worker2.Start())
	defer worker2.Stop()

	worker3 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v3,
		},
	})
	ts.NoError(worker3.Start())
	defer worker3.Stop()

	ts.Eventually(func() bool {
		iter, err := ts.client.WorkerDeploymentClient().List(ctx, client.WorkerDeploymentListOptions{
			PageSize: 1,
		})
		ts.NoError(err)

		var deployments []*client.WorkerDeploymentListEntry
		for iter.HasNext() {
			depl, err := iter.Next()
			if err != nil {
				return false
			}
			if strings.HasPrefix(depl.Name, uuid) {
				deployments = append(deployments, depl)
			}
		}

		res := []string{}
		for _, depl := range deployments {
			if depl.RoutingConfig.CurrentVersion != nil {
				return false
			}
			res = append(res, depl.Name)
		}
		sort.Strings(res)
		return reflect.DeepEqual(res, []string{deploymentName1, deploymentName2})
	}, 5*time.Second, 100*time.Millisecond)
}

func (ts *WorkerDeploymentTestSuite) TestDeploymentDrainage() {
	skipOnCloud(ts.T(), cloudNeedsAdaptation, "Cloud uses the default 180-second drainage visibility grace period")
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	// default VersionDrainageStatusVisibilityGracePeriod is 180 seconds
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Second)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "2.0",
	}

	// Start two workers:
	// 1.0) Pinned and 2.0) AutoUpgrade
	//
	// SetCurrent to 1.0) show no drainage in 1.0) and 2.0)
	// Start workflow on 1.0)
	// SetCurrent to 2.0) show 1.0) draining and 2.0) not draining
	// Signal workflow to complete, show 1.0) drained

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	ts.NoError(worker1.Start())
	defer worker1.Stop()

	worker1.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedOne, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})

	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})
	ts.NoError(worker2.Start())
	defer worker2.Stop()

	worker2.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedTwo, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
	})

	ts.NoError(worker2.Start())
	defer worker2.Stop()

	// SetCurrent to 1.0

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)

	response2, err := dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, "")

	// Show no drainage

	desc, err := dHandle.DescribeVersion(ctx, client.WorkerDeploymentDescribeVersionOptions{
		BuildID: v1.BuildID,
	})
	ts.NoError(err)
	// Current
	ts.Nil(desc.Info.DrainageInfo)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v2)
	desc, err = dHandle.DescribeVersion(ctx, client.WorkerDeploymentDescribeVersionOptions{
		BuildID: v2.BuildID,
	})
	ts.NoError(err)
	// No workflows started
	ts.Nil(desc.Info.DrainageInfo)

	// Start workflow on 1.0)

	handle1, err := ts.client.ExecuteWorkflow(ctx, ts.startWorkflowOptions("1"), "WaitSignalToStartVersioned")
	ts.NoError(err)

	ts.waitForWorkflowRunningOnVersion(ctx, handle1, v1.BuildID)

	// SetCurrent to 2.0)
	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: response2.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v2.BuildID, "")

	// Show 1.0) Draining and 2.0) not

	ts.waitForDrainage(ctx, dHandle, v1.BuildID, client.WorkerDeploymentVersionDrainageStatusDraining)

	desc, err = dHandle.DescribeVersion(ctx, client.WorkerDeploymentDescribeVersionOptions{
		BuildID: v2.BuildID,
	})
	ts.NoError(err)
	// Current
	ts.Nil(desc.Info.DrainageInfo)

	// Signal workflow to completion

	ts.NoError(ts.client.SignalWorkflow(ctx, handle1.GetID(), handle1.GetRunID(), "start-signal", "prefix"))

	var result string
	ts.NoError(handle1.Get(ctx, &result))
	// was Pinned
	ts.True(IsWorkerVersionOne(result))

	resp, err := ts.client.DescribeWorkflowExecution(ctx, handle1.GetID(), handle1.GetRunID())
	ts.NoError(err)
	ts.Equal(enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, resp.GetWorkflowExecutionInfo().GetStatus())

	// 1.0) Drained 2.0) current/no drainage

	ts.waitForDrainage(ctx, dHandle, v1.BuildID, client.WorkerDeploymentVersionDrainageStatusDrained)

	desc, err = dHandle.DescribeVersion(ctx, client.WorkerDeploymentDescribeVersionOptions{
		BuildID: v2.BuildID,
	})
	ts.NoError(err)
	// Current
	ts.Nil(desc.Info.DrainageInfo)
}

func (ts *WorkerDeploymentTestSuite) TestRampVersions() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "2.0",
	}

	// Two workers:
	// 1.0) and 2.0) both pinned by default
	// SetCurrent to 1.0
	// Ramp 100% to 2.0)
	// Two workflows:
	//  Verify they end in 2.0)
	// Ramp  0% to 2.0)
	// Two workflows:
	//  Verify they end in 1.0)
	// Ramp 50% to 2.0
	// Repeat workflow until one ends in 2.0

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	worker1.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedOne, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})

	ts.NoError(worker1.Start())
	defer worker1.Stop()

	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})

	worker2.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedTwo, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})

	ts.NoError(worker2.Start())
	defer worker2.Stop()

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)

	response2, err := dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v2)

	// Ramp 100% to 2.0

	response3, err := dHandle.SetRampingVersion(ctx, client.WorkerDeploymentSetRampingVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: response2.ConflictToken,
		Percentage:    float32(100.0),
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, v2.BuildID)

	ts.True(!ts.runWorkflowAndCheckV1(ctx, "1"))
	ts.True(!ts.runWorkflowAndCheckV1(ctx, "2"))

	// Ramp 0% to 2.0
	response4, err := dHandle.SetRampingVersion(ctx, client.WorkerDeploymentSetRampingVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: response3.ConflictToken,
		Percentage:    float32(0.0),
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, v2.BuildID)

	ts.True(ts.runWorkflowAndCheckV1(ctx, "1"))
	ts.True(ts.runWorkflowAndCheckV1(ctx, "2"))

	// Ramp 50% to 2.0
	_, err = dHandle.SetRampingVersion(ctx, client.WorkerDeploymentSetRampingVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: response4.ConflictToken,
		Percentage:    float32(50.0),
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, v2.BuildID)

	// very likely probability (1-2^33) of success
	ts.Eventually(func() bool {
		return !ts.runWorkflowAndCheckV1(ctx, uuid.NewString())
	}, 5*time.Second, 100*time.Millisecond)
}

func (ts *WorkerDeploymentTestSuite) TestRampVersion_AllowNoPollers() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	// Setting Ramp without the AllowNoPollers flag fails when there are no pollers
	_, err := dHandle.SetRampingVersion(ctx, client.WorkerDeploymentSetRampingVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: nil,
		Percentage:    float32(100.0),
	})
	ts.Error(err)

	// Setting Ramp with the AllowNoPollers flag succeeds when there are no pollers
	_, err = dHandle.SetRampingVersion(ctx, client.WorkerDeploymentSetRampingVersionOptions{
		BuildID:        v1.BuildID,
		ConflictToken:  nil,
		Percentage:     float32(100.0),
		AllowNoPollers: true,
	})
	ts.NoError(err)

	// Verify RoutingConfig is as expected
	response2, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)
	ts.Equal(v1.BuildID, response2.Info.RoutingConfig.RampingVersion.BuildID)
	ts.Equal(float32(100.0), response2.Info.RoutingConfig.RampingVersionPercentage)
	ts.Nil(response2.Info.RoutingConfig.CurrentVersion)
}

func (ts *WorkerDeploymentTestSuite) TestSetManagerIdentity() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	worker1.RegisterWorkflowWithOptions(ts.workflows.WaitSignalToStartVersionedOne, workflow.RegisterOptions{
		Name:               "WaitSignalToStartVersioned",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})

	ts.NoError(worker1.Start())
	defer worker1.Stop()

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	// Check that initial manager identity is empty
	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)
	ts.Equal("", response1.Info.ManagerIdentity)

	// Set arbitrary ManagerIdentity
	_, err = dHandle.SetManagerIdentity(ctx, client.WorkerDeploymentSetManagerIdentityOptions{
		ManagerIdentity: "foo",
		ConflictToken:   response1.ConflictToken,
	})
	ts.NoError(err)

	// Check that manager identity is set to foo
	response3, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)
	ts.Equal("foo", response3.Info.ManagerIdentity)

	// Set self as ManagerIdentity
	_, err = dHandle.SetManagerIdentity(ctx, client.WorkerDeploymentSetManagerIdentityOptions{
		Self:          true,
		Identity:      "my-identity",
		ConflictToken: response3.ConflictToken,
	})
	ts.NoError(err)

	// Check that manager identity is set to self
	response5, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)
	ts.Equal("my-identity", response5.Info.ManagerIdentity)

	// Unset ManagerIdentity
	_, err = dHandle.SetManagerIdentity(ctx, client.WorkerDeploymentSetManagerIdentityOptions{
		ManagerIdentity: "",
		ConflictToken:   response5.ConflictToken,
	})
	ts.NoError(err)

	// Check that manager identity is empty
	response7, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)
	ts.Equal("", response7.Info.ManagerIdentity)

	// Invalid set ManagerIdentity
	_, err = dHandle.SetManagerIdentity(ctx, client.WorkerDeploymentSetManagerIdentityOptions{
		ManagerIdentity: "foo",
		Self:            true,
		ConflictToken:   response7.ConflictToken,
	})
	ts.Error(err)
}

func (ts *WorkerDeploymentTestSuite) TestCurrentVersion_AllowNoPollers() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	// Setting Current without the AllowNoPollers flag fails when there are no pollers
	_, err := dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: nil,
	})
	ts.Error(err)

	// Setting Current with the AllowNoPollers flag succeeds when there are no pollers
	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:        v1.BuildID,
		ConflictToken:  nil,
		AllowNoPollers: true,
	})
	ts.NoError(err)

	// Verify RoutingConfig is as expected
	response2, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)
	ts.Equal(v1.BuildID, response2.Info.RoutingConfig.CurrentVersion.BuildID)
	ts.Equal(float32(0), response2.Info.RoutingConfig.RampingVersionPercentage)
	ts.Nil(response2.Info.RoutingConfig.RampingVersion)
}

func (ts *WorkerDeploymentTestSuite) TestDeleteDeployment() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	// TODO(antlai-temporal): find ways to speed up deletion
	ts.T().Skip("Taking over 5 min to detect no active pollers in server v1.27.0-128.4")
	ctx, cancel := context.WithTimeout(context.Background(), 310*time.Second)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}

	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})

	ts.NoError(worker1.Start())

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	ts.waitForWorkerDeployment(ctx, dHandle)

	// No pollers
	worker1.Stop()
	ts.client.Close()

	client2, err := ts.newIntegrationTestClient()
	ts.NoError(err)
	ts.client = client2

	dHandle = ts.client.WorkerDeploymentClient().GetHandle(deploymentName)

	// Delete version
	ts.Eventually(func() bool {
		_, err := dHandle.DeleteVersion(ctx, client.WorkerDeploymentDeleteVersionOptions{
			BuildID:      v1.BuildID,
			SkipDrainage: true,
		})
		if err != nil {
			return false
		}
		resp, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
		ts.NoError(err)
		return len(resp.Info.VersionSummaries) == 0
	}, 305*time.Second, 1000*time.Millisecond)

	// Delete deployment with no versions
	_, err = ts.client.WorkerDeploymentClient().Delete(ctx, client.WorkerDeploymentDeleteOptions{
		Name: deploymentName,
	})
	ts.NoError(err)

	ts.Eventually(func() bool {
		iter, err := ts.client.WorkerDeploymentClient().List(ctx, client.WorkerDeploymentListOptions{})
		ts.NoError(err)

		for iter.HasNext() {
			depl, err := iter.Next()
			if err != nil {
				return false
			}
			if depl.Name == deploymentName {
				return false
			}
		}
		return true
	}, 305*time.Second, 1000*time.Millisecond)
}

func (ts *WorkerDeploymentTestSuite) TestContinueAsNewWithVersionUpgrade() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "2.0",
	}

	// Two workers:
	// 1.0) and 2.0) both with no default versioning behavior
	// SetCurrent to 1.0
	// Workflow (annotated as Pinned):
	// - Start and poll for GetTargetWorkerDeploymentVersionChanged()
	// - If target version changed, continue as new with AutoUpgrade behavior
	// Verify workflow returns 2.0.

	// Define v1.0 of the workflow and start polling
	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	worker1.RegisterWorkflowWithOptions(ts.workflows.ContinueAsNewWithVersionUpgradeV1, workflow.RegisterOptions{
		Name:               "ContinueAsNewWithVersionUpgrade",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})
	ts.NoError(worker1.Start())
	defer worker1.Stop()

	// Define v2.0 of the workflow and start polling
	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})
	worker2.RegisterWorkflowWithOptions(ts.workflows.ContinueAsNewWithVersionUpgradeV2, workflow.RegisterOptions{
		Name:               "ContinueAsNewWithVersionUpgrade",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})
	ts.NoError(worker2.Start())
	defer worker2.Stop()

	// Wait for the deployment to be ready
	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)
	ts.waitForWorkerDeployment(ctx, dHandle)
	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	// Wait for version 1.0 to be ready
	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)

	// Set version 1.0 as current
	response2, err := dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)

	// Wait for v1.0-as-Current Deployment Routing Config to be propagated to all task queues
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, "")

	// Start workflow
	wfHandle, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions("test-continueasnew-with-version-upgrade"),
		"ContinueAsNewWithVersionUpgrade",
		0,
	)
	ts.NoError(err)

	// Wait for workflow to complete one WFT on v1.0
	ts.waitForWorkflowRunningOnVersion(ctx, wfHandle, v1.BuildID)

	// Wait for version 2.0 to be ready
	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v2)

	// Set version 2.0 as current
	_, err = dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: response2.ConflictToken,
	})
	ts.NoError(err)

	// Wait for v2.0-as-Current Deployment Routing Config to be propagated to all task queues
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v2.BuildID, "")

	// Expect workflow to return "v2.0", indicating that it continued-as-new and completed on v2
	var result string
	ts.NoError(wfHandle.Get(ctx, &result))
	ts.Equal("v2.0", result)
}

func (ts *WorkerDeploymentTestSuite) TestContinueAsNewWithRampingVersion() {
	if os.Getenv("DISABLE_SERVER_1_27_TESTS") != "" {
		ts.T().Skip("temporal server 1.27+ required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	deploymentName := "deploy-test-" + uuid.NewString()
	v1 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "1.0",
	}
	v2 := worker.WorkerDeploymentVersion{
		DeploymentName: deploymentName,
		BuildID:        "2.0",
	}

	// Keep current at 1.0 and ramp 0% to 2.0. A continued run with
	// UseRampingVersion should still start on 2.0.
	worker1 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v1,
		},
	})
	worker1.RegisterWorkflowWithOptions(ts.workflows.ContinueAsNewWithRampingVersionV1, workflow.RegisterOptions{
		Name:               "ContinueAsNewWithRampingVersion",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})
	ts.NoError(worker1.Start())
	defer worker1.Stop()

	worker2 := worker.New(ts.client, ts.taskQueueName, worker.Options{
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning: true,
			Version:       v2,
		},
	})
	worker2.RegisterWorkflowWithOptions(ts.workflows.ContinueAsNewWithRampingVersionV2, workflow.RegisterOptions{
		Name:               "ContinueAsNewWithRampingVersion",
		VersioningBehavior: workflow.VersioningBehaviorPinned,
	})
	ts.NoError(worker2.Start())
	defer worker2.Stop()

	dHandle := ts.client.WorkerDeploymentClient().GetHandle(deploymentName)
	ts.waitForWorkerDeployment(ctx, dHandle)
	response1, err := dHandle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	ts.NoError(err)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v1)
	response2, err := dHandle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{
		BuildID:       v1.BuildID,
		ConflictToken: response1.ConflictToken,
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, "")

	wfHandle, err := ts.client.ExecuteWorkflow(
		ctx,
		ts.startWorkflowOptions("test-continueasnew-with-ramping-version"),
		"ContinueAsNewWithRampingVersion",
		0,
	)
	ts.NoError(err)
	ts.waitForWorkflowRunningOnVersion(ctx, wfHandle, v1.BuildID)

	ts.waitForWorkerDeploymentVersion(ctx, dHandle, v2)
	// Set ramping percentage to 0%, ramping should still occur due to CaN.
	_, err = dHandle.SetRampingVersion(ctx, client.WorkerDeploymentSetRampingVersionOptions{
		BuildID:       v2.BuildID,
		ConflictToken: response2.ConflictToken,
		Percentage:    float32(0.0),
	})
	ts.NoError(err)
	ts.waitForWorkerDeploymentRoutingConfigPropagation(ctx, deploymentName, v1.BuildID, v2.BuildID)

	ts.NoError(ts.client.SignalWorkflow(ctx, wfHandle.GetID(), wfHandle.GetRunID(), "continue-as-new", nil))

	var result string
	ts.NoError(wfHandle.Get(ctx, &result))
	ts.Equal("v2.0", result)
}
