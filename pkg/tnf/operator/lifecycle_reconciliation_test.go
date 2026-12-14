package operator

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	pacmkrv1 "github.com/openshift/api/etcd/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/v1helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"

	"github.com/openshift/cluster-etcd-operator/pkg/operator/ceohelpers"
	"github.com/openshift/cluster-etcd-operator/pkg/tnf/pkg/generation"
	"github.com/openshift/cluster-etcd-operator/pkg/tnf/pkg/pacemaker"
	"github.com/openshift/cluster-etcd-operator/pkg/tnf/pkg/tools"
)

func generationManager(t *testing.T) (*pacemakerLifecycleManager, factory.SyncContext) {
	t.Helper()
	t.Setenv("OPERATOR_IMAGE", "operator:v1")
	objects := []runtime.Object{}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	pmNodes := []pacmkrv1.PacemakerClusterNodeStatus{}
	for i := 0; i < 2; i++ {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("master-%d", i), UID: types.UID(fmt.Sprintf("uid-%d", i)), Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""}}, Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: fmt.Sprintf("10.0.0.%d", i+1)}}, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
		require.NoError(t, indexer.Add(node))
		objects = append(objects, node)
		pmNodes = append(pmNodes, pacmkrv1.PacemakerClusterNodeStatus{NodeName: node.Name, Addresses: []pacmkrv1.PacemakerNodeAddress{{Address: node.Status.Addresses[0].Address}}})
	}
	client := fake.NewClientset(objects...)
	client.PrependReactor("create", "configmaps", func(action clienttesting.Action) (bool, runtime.Object, error) {
		cm := action.(clienttesting.CreateAction).GetObject().(*corev1.ConfigMap)
		cm.UID = types.UID(cm.Name)
		return false, nil, nil
	})
	pmIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, pmIndexer.Add(&pacmkrv1.PacemakerCluster{ObjectMeta: metav1.ObjectMeta{Name: pacemaker.PacemakerClusterResourceName}, Status: pacmkrv1.PacemakerClusterStatus{Nodes: &pmNodes, LastUpdated: metav1.Now()}}))
	op := v1helpers.NewFakeStaticPodOperatorClient(&operatorv1.StaticPodOperatorSpec{OperatorSpec: operatorv1.OperatorSpec{ManagementState: operatorv1.Managed}}, &operatorv1.StaticPodOperatorStatus{OperatorStatus: operatorv1.OperatorStatus{Conditions: []operatorv1.OperatorCondition{{Type: ceohelpers.OperatorConditionExternalEtcdHasCompletedTransition, Status: operatorv1.ConditionTrue}}}}, nil, nil)
	syncCtx := factory.NewSyncContext("test", events.NewInMemoryRecorder("test", clock.RealClock{}))
	t.Cleanup(syncCtx.Queue().ShutDown)
	return &pacemakerLifecycleManager{kubeClient: client, operatorClient: op, controlPlaneNodeInformer: &mockNodeInformer{indexer: indexer, synced: true}, pacemakerInformer: &mockPacemakerInformer{indexer: pmIndexer}}, syncCtx
}

func TestGenerationSurplusControlPlanes(t *testing.T) {
	type step struct {
		nodes, target string
		generation    int
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"remove first", []step{{"01", "01", 1}, {"0", "0", 2}, {"02", "02", 3}}},
		{"add first", []step{{"01", "01", 1}, {"012", "01", 1}, {"02", "02", 2}}},
		{"unchanged members", []step{{"01", "01", 1}, {"012", "01", 1}, {"0123", "01", 1}, {"012", "01", 1}, {"01", "01", 1}}},
		{"four nodes", []step{{"01", "01", 1}, {"012", "01", 1}, {"0123", "01", 1}, {"013", "01", 1}, {"0123", "01", 1}, {"023", "0", 2}, {"03", "03", 3}}},
		{"already expanded", []step{{"0123", "01", 1}, {"023", "0", 2}, {"03", "03", 3}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, syncCtx := generationManager(t)
			template := mustListGenerationNodes(t, c)[0]
			for _, step := range tc.steps {
				objects := []interface{}{}
				for _, id := range step.nodes {
					node := template.DeepCopy()
					node.Name, node.UID = "master-"+string(id), types.UID("uid-"+string(id))
					node.Status.Addresses[0].Address = fmt.Sprintf("10.0.0.%d", id-'0'+1)
					if tc.name == "already expanded" && len(step.nodes) > 2 && id > '1' {
						node.Status.Addresses = nil
					}
					objects = append(objects, node)
				}
				require.NoError(t, c.controlPlaneNodeInformer.GetIndexer().Replace(objects, ""))
				assert.NoError(t, c.reconcileGeneration(ctx, syncCtx), "control-plane nodes %s", step.nodes)
				records, err := generation.Records(ctx, c.kubeClient)
				require.NoError(t, err)
				require.Len(t, records, step.generation, "membership generation for control-plane nodes %s", step.nodes)
				record := &records[len(records)-1]
				snapshot, err := generation.Decode(record)
				require.NoError(t, err)
				require.Equal(t, int64(step.generation), snapshot.Generation)
				target := ""
				for _, node := range snapshot.Nodes {
					target += strings.TrimPrefix(node.Name, "master-")
				}
				require.Equal(t, step.target, target, "control-plane nodes %s", step.nodes)
				if record.Annotations[generation.CompletedAt] == "" {
					// Model a completed, cleaned-up attempt before the next node change.
					record.Annotations[generation.CompletedAt] = time.Now().UTC().Format(time.RFC3339)
					record.Annotations[generation.CompletedRecordUID] = string(record.UID)
					record.Annotations[generation.CompletedJob] = generation.JobName(snapshot.Generation, 1)
					_, err = c.kubeClient.CoreV1().ConfigMaps(generation.Namespace).Update(ctx, record, metav1.UpdateOptions{})
					require.NoError(t, err)
					members := []pacmkrv1.PacemakerClusterNodeStatus{}
					for _, node := range snapshot.Nodes {
						members = append(members, pacmkrv1.PacemakerClusterNodeStatus{NodeName: node.Name, Addresses: []pacmkrv1.PacemakerNodeAddress{{Address: node.IP}}})
					}
					require.NoError(t, c.pacemakerInformer.GetIndexer().Update(&pacmkrv1.PacemakerCluster{ObjectMeta: metav1.ObjectMeta{Name: pacemaker.PacemakerClusterResourceName}, Status: pacmkrv1.PacemakerClusterStatus{Nodes: &members, LastUpdated: metav1.Now()}}))
				}
			}
		})
	}
}

func TestGenerationPersistsAcrossRestartAndReplacement(t *testing.T) {
	ctx := context.Background()
	c, syncCtx := generationManager(t)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx)) // Persist before execution.
	records, err := generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Len(t, records, 1)
	copy := pacemakerLifecycleManager{kubeClient: c.kubeClient, operatorClient: c.operatorClient, controlPlaneNodeInformer: c.controlPlaneNodeInformer, pacemakerInformer: c.pacemakerInformer} // Simulate restart.
	require.NoError(t, copy.reconcileGeneration(ctx, syncCtx))
	job, err := c.kubeClient.BatchV1().Jobs(generation.Namespace).Get(ctx, generation.JobName(1, 1), metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "master-0", job.Spec.Template.Spec.NodeName)
	require.Equal(t, string(records[0].UID), job.Spec.Template.Spec.Containers[0].Env[len(job.Spec.Template.Spec.Containers[0].Env)-1].Value)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	job.Status.CompletionTime = &metav1.Time{Time: time.Now()}
	_, err = c.kubeClient.BatchV1().Jobs(generation.Namespace).UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	records, err = generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, job.Name, records[0].Annotations[generation.CompletedJob])
	node, err := c.kubeClient.CoreV1().Nodes().Get(ctx, "master-1", metav1.GetOptions{})
	require.NoError(t, err)

	node.Status.Conditions[0].Status = corev1.ConditionFalse
	_, err = c.kubeClient.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.controlPlaneNodeInformer.GetIndexer().Update(node))
	require.NoError(t, copy.reconcileGeneration(ctx, syncCtx))
	list, err := c.kubeClient.BatchV1().Jobs(generation.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1, "readiness changes must not rerun a completed generation")
	require.NoError(t, c.kubeClient.BatchV1().Jobs(generation.Namespace).Delete(ctx, job.Name, metav1.DeleteOptions{}))
	require.NoError(t, copy.reconcileGeneration(ctx, syncCtx))
	list, err = c.kubeClient.BatchV1().Jobs(generation.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, list.Items, "recorded completion survives Job cleanup")
	node.Status.Conditions[0].Status = corev1.ConditionTrue
	node.UID = "replacement"
	_, err = c.kubeClient.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.controlPlaneNodeInformer.GetIndexer().Update(node))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	records, err = generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Len(t, records, 2)
	s, err := generation.Decode(&records[1])
	require.NoError(t, err)
	require.Equal(t, types.UID("replacement"), s.Nodes[1].UID)
	require.Equal(t, types.UID("uid-1"), s.Previous[1].UID)
	for _, image := range []string{"operator:v2", "operator:v3"} {
		t.Setenv("OPERATOR_IMAGE", image)
		require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
		records, err = generation.Records(ctx, c.kubeClient)
		require.NoError(t, err)
		s, err = generation.Decode(&records[len(records)-1])
		require.NoError(t, err)
		require.Equal(t, image, s.Image)
		require.Equal(t, types.UID("uid-1"), s.Previous[1].UID)
	}
}

func TestGenerationCompletionPrecedesExecutorChangeRetry(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		recorded, terminatingPod, jobGone, repair bool
	}{
		{name: "successful Job before completion is recorded"},
		{name: "recorded completion with a terminating Pod", recorded: true, terminatingPod: true},
		{name: "recorded completion after Job cleanup", recorded: true, terminatingPod: true, jobGone: true},
		{name: "recorded completion during deferred repair", recorded: true, jobGone: true, repair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, syncCtx := generationManager(t)
			require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
			require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
			jobClient := c.kubeClient.BatchV1().Jobs(generation.Namespace)
			job, err := jobClient.Get(ctx, generation.JobName(1, 1), metav1.GetOptions{})
			require.NoError(t, err)
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			job.Status.CompletionTime = &metav1.Time{Time: time.Now()}
			_, err = jobClient.UpdateStatus(ctx, job, metav1.UpdateOptions{})
			require.NoError(t, err)
			if tc.recorded {
				require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
			}
			if tc.jobGone {
				require.NoError(t, jobClient.Delete(ctx, job.Name, metav1.DeleteOptions{}))
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "older-attempt", Namespace: generation.Namespace, DeletionTimestamp: &metav1.Time{Time: time.Now()}, Labels: map[string]string{"app.kubernetes.io/name": tools.JobTypeUpdateSetup.GetNameLabelValue()}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
			if tc.terminatingPod {
				_, err = c.kubeClient.CoreV1().Pods(generation.Namespace).Create(ctx, pod, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			node, err := c.kubeClient.CoreV1().Nodes().Get(ctx, "master-1", metav1.GetOptions{})
			require.NoError(t, err)
			node.Status.Conditions[0].Status = corev1.ConditionFalse
			_, err = c.kubeClient.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.controlPlaneNodeInformer.GetIndexer().Update(node))
			if tc.repair {
				obj, _, err := c.pacemakerInformer.GetIndexer().GetByKey(pacemaker.PacemakerClusterResourceName)
				require.NoError(t, err)
				cr := obj.(*pacmkrv1.PacemakerCluster).DeepCopy()
				members := (*cr.Status.Nodes)[:1]
				cr.Status.Nodes = &members
				cr.Status.LastUpdated = metav1.NewTime(job.Status.CompletionTime.Add(-time.Second))
				require.NoError(t, c.pacemakerInformer.GetIndexer().Update(cr))
			}
			for range 2 {
				require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
			}
			records, err := generation.Records(ctx, c.kubeClient)
			require.NoError(t, err)
			require.Len(t, records, 1)
			state, err := readExecution(&records[0])
			require.NoError(t, err)
			require.Equal(t, 1, state.FirstAttempt, "executor changes must not discard a successful attempt")
			require.Equal(t, 1, state.LastAttempt, "executor changes must not schedule another attempt after success")
			if tc.terminatingPod {
				require.NoError(t, c.kubeClient.CoreV1().Pods(generation.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}))
				require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
				records, err = generation.Records(ctx, c.kubeClient)
				require.NoError(t, err)
				require.Len(t, records, 1)
			}
			require.Equal(t, job.Name, records[0].Annotations[generation.CompletedJob])
			require.Equal(t, string(records[0].UID), records[0].Annotations[generation.CompletedRecordUID])
			require.Equal(t, job.Status.CompletionTime.UTC().Format(time.RFC3339), records[0].Annotations[generation.CompletedAt])
			list, err := jobClient.List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			if tc.jobGone {
				require.Empty(t, list.Items)
			} else {
				require.Len(t, list.Items, 1)
				require.Equal(t, job.Name, list.Items[0].Name)
			}
		})
	}
}

func TestGenerationMCOAllowsWorkWithoutRemoval(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint("missing member=", missing), func(t *testing.T) {
			ctx := context.Background()
			c, syncCtx := generationManager(t)
			node, err := c.kubeClient.CoreV1().Nodes().Get(ctx, "master-1", metav1.GetOptions{})
			require.NoError(t, err)
			node.Annotations = map[string]string{"machineconfiguration.openshift.io/state": "Working"}
			_, err = c.kubeClient.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
			require.NoError(t, err)
			if missing {
				obj, _, err := c.pacemakerInformer.GetIndexer().GetByKey(pacemaker.PacemakerClusterResourceName)
				require.NoError(t, err)
				cr := obj.(*pacmkrv1.PacemakerCluster).DeepCopy()
				nodes := (*cr.Status.Nodes)[:1]
				cr.Status.Nodes = &nodes
				require.NoError(t, c.pacemakerInformer.GetIndexer().Update(cr))
			}
			require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
			records, err := generation.Records(ctx, c.kubeClient)
			require.NoError(t, err)
			require.Len(t, records, 1, "MCO does not prevent recording decisions")
			require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
			_, err = c.kubeClient.BatchV1().Jobs(generation.Namespace).Get(ctx, generation.JobName(1, 1), metav1.GetOptions{})
			require.NoError(t, err, "matching membership and add-only recovery need no MCO exception")
		})
	}
}

func TestSuccessfulGenerationDoesNotHideNewDrift(t *testing.T) {
	ctx := context.Background()
	c, syncCtx := generationManager(t)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	job, err := c.kubeClient.BatchV1().Jobs(generation.Namespace).Get(ctx, generation.JobName(1, 1), metav1.GetOptions{})
	require.NoError(t, err)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	job.Status.CompletionTime = &metav1.Time{Time: time.Now().Add(-3 * time.Minute)}
	_, err = c.kubeClient.BatchV1().Jobs(generation.Namespace).UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	obj, _, err := c.pacemakerInformer.GetIndexer().GetByKey(pacemaker.PacemakerClusterResourceName)
	require.NoError(t, err)
	cr := obj.(*pacmkrv1.PacemakerCluster).DeepCopy()
	members := (*cr.Status.Nodes)[:1]
	cr.Status.Nodes = &members
	cr.Status.LastUpdated = metav1.Now()
	require.NoError(t, c.pacemakerInformer.GetIndexer().Update(cr))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	records, err := generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Len(t, records, 2)
}

func TestGenerationDiscoveryWithoutPacemakerStatus(t *testing.T) {
	ctx := context.Background()
	c, syncCtx := generationManager(t)
	indexer := c.pacemakerInformer.GetIndexer()
	cr, _, err := indexer.GetByKey(pacemaker.PacemakerClusterResourceName)
	require.NoError(t, err)
	require.NoError(t, indexer.Delete(cr))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	records, err := generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Len(t, records, 1)

	node, err := c.kubeClient.CoreV1().Nodes().Get(ctx, "master-0", metav1.GetOptions{})
	require.NoError(t, err)
	node.Annotations = map[string]string{"machineconfiguration.openshift.io/state": "Working"}
	_, err = c.kubeClient.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
	require.NoError(t, err)
	emptyCR := cr.(*pacmkrv1.PacemakerCluster).DeepCopy()
	emptyMembers := []pacmkrv1.PacemakerClusterNodeStatus{}
	emptyCR.Status.Nodes = &emptyMembers
	require.NoError(t, indexer.Add(emptyCR))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	jobClient := c.kubeClient.BatchV1().Jobs(generation.Namespace)
	job, err := jobClient.Get(ctx, generation.JobName(1, 1), metav1.GetOptions{})
	require.NoError(t, err, "unknown membership uses live runner checks during MCO")
	require.NoError(t, indexer.Delete(emptyCR))
	require.Equal(t, "master-0", job.Spec.Template.Spec.NodeName)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	_, err = jobClient.UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	job, err = jobClient.Get(ctx, generation.JobName(1, 2), metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "master-1", job.Spec.Template.Spec.NodeName, "try the next Ready candidate after failure")
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	job.Status.CompletionTime = &metav1.Time{Time: time.Now()}
	_, err = jobClient.UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	records, err = generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Len(t, records, 2)
	snapshot, err := generation.Decode(&records[1])
	require.NoError(t, err)
	require.True(t, snapshot.Discovery, "verify unchanged desired state in a new generation")
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	job, err = jobClient.Get(ctx, generation.JobName(2, 1), metav1.GetOptions{})
	require.NoError(t, err)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	job.Status.CompletionTime = &metav1.Time{Time: time.Now()}
	_, err = jobClient.UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	records, err = generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Len(t, records, 2, "a collector outage must not create a new discovery job every sync")
}

func TestFailedGenerationRemainsDegradedUntilSuccess(t *testing.T) {
	ctx := context.Background()
	c, syncCtx := generationManager(t)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	jobClient := c.kubeClient.BatchV1().Jobs(generation.Namespace)
	for attempt := 1; attempt <= 5; attempt++ {
		require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
		job, err := jobClient.Get(ctx, generation.JobName(1, attempt), metav1.GetOptions{})
		require.NoError(t, err, "retry after backoff expires")
		require.Equal(t, fmt.Sprintf("master-%d", (attempt-1)%2), job.Spec.Template.Spec.NodeName)
		_, status, _, err := c.operatorClient.GetOperatorState()
		require.NoError(t, err)
		require.Equal(t, attempt > 1, v1helpers.IsOperatorConditionTrue(status.Conditions, "TNFUpdateSetupJobDegraded"))
		list, err := jobClient.List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		require.LessOrEqual(t, len(list.Items), 2, "retain the latest stopped attempt and its running replacement")
		condition := batchv1.JobFailed
		if attempt == 5 {
			condition = batchv1.JobComplete
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
		_, err = jobClient.UpdateStatus(ctx, job, metav1.UpdateOptions{})
		require.NoError(t, err)
		c = &pacemakerLifecycleManager{kubeClient: c.kubeClient, operatorClient: c.operatorClient, controlPlaneNodeInformer: c.controlPlaneNodeInformer, pacemakerInformer: c.pacemakerInformer}
		if condition == batchv1.JobFailed {
			for event := 0; event < 2; event++ {
				require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
				_, err = jobClient.Get(ctx, generation.JobName(1, attempt+1), metav1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err), "restart and informer events must respect backoff")
				_, status, _, err = c.operatorClient.GetOperatorState()
				require.NoError(t, err)
				require.True(t, v1helpers.IsOperatorConditionTrue(status.Conditions, "TNFUpdateSetupJobDegraded"))
			}
			job.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-11 * time.Minute))
			_, err = jobClient.UpdateStatus(ctx, job, metav1.UpdateOptions{})
			require.NoError(t, err)
		}
	}
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	_, status, _, err := c.operatorClient.GetOperatorState()
	require.NoError(t, err)
	require.True(t, v1helpers.IsOperatorConditionFalse(status.Conditions, "TNFUpdateSetupJobDegraded"))
	list, err := jobClient.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 1, "retain the successful Job for completion validation")
	require.Equal(t, generation.JobName(1, 5), list.Items[0].Name)
}

func TestGenerationRetryBackoff(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		attempt int
		delay   time.Duration
	}{{1, 15 * time.Second}, {2, 22500 * time.Millisecond}, {100, 10 * time.Minute}} {
		for _, condition := range []batchv1.JobConditionType{batchv1.JobFailed, batchv1.JobFailureTarget} {
			t.Run(fmt.Sprint(tc.attempt, "/", condition), func(t *testing.T) {
				job := &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(now)}}}}
				require.Equal(t, tc.delay, generationRetryAfter(job, tc.attempt, now))
				require.Equal(t, tc.delay-time.Second, generationRetryAfter(job, tc.attempt, now.Add(time.Second)))
			})
		}
	}
}

func TestGenerationRetiresLegacyJobBeforeRecording(t *testing.T) {
	ctx := context.Background()
	c, syncCtx := generationManager(t)
	legacy := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "tnf-update-setup-job", Namespace: generation.Namespace, Labels: map[string]string{"app.kubernetes.io/name": "tnf-update-setup-job"}}}
	_, err := c.kubeClient.BatchV1().Jobs(generation.Namespace).Create(ctx, legacy, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	records, err := generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Empty(t, records, "legacy execution must stop first")
	legacy.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	_, err = c.kubeClient.BatchV1().Jobs(generation.Namespace).UpdateStatus(ctx, legacy, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	list, err := c.kubeClient.BatchV1().Jobs(generation.Namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, list.Items)
	records, err = generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Empty(t, records, "legacy success cannot prove a recorded generation")
	legacyPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "legacy-orphan", Namespace: generation.Namespace, Labels: map[string]string{"app": "tnf-job", "batch.kubernetes.io/job-name": legacy.Name}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	_, err = c.kubeClient.CoreV1().Pods(generation.Namespace).Create(ctx, legacyPod, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	records, err = generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Empty(t, records, "a legacy Pod without the newer application label must stop before migration")
	require.NoError(t, c.kubeClient.CoreV1().Pods(generation.Namespace).Delete(ctx, legacyPod.Name, metav1.DeleteOptions{}))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	records, err = generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	require.Len(t, records, 1)
}

func mustListGenerationNodes(t *testing.T, c *pacemakerLifecycleManager) []*corev1.Node {
	t.Helper()
	objects := c.controlPlaneNodeInformer.GetIndexer().List()
	nodes := make([]*corev1.Node, 0, len(objects))
	for _, obj := range objects {
		nodes = append(nodes, obj.(*corev1.Node))
	}
	return nodes
}

type generationStatusClient struct {
	v1helpers.StaticPodOperatorClient
	writes int
}

func (c *generationStatusClient) UpdateOperatorStatus(ctx context.Context, version string, status *operatorv1.OperatorStatus) (*operatorv1.OperatorStatus, error) {
	c.writes++
	return c.StaticPodOperatorClient.UpdateOperatorStatus(ctx, version, status)
}

func TestGenerationFailureStatusDoesNotLoop(t *testing.T) {
	ctx := context.Background()
	c, syncCtx := generationManager(t)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	jobClient := c.kubeClient.BatchV1().Jobs(generation.Namespace)
	job, err := jobClient.Get(ctx, generation.JobName(1, 1), metav1.GetOptions{})
	require.NoError(t, err)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
	_, err = jobClient.UpdateStatus(ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	client := &generationStatusClient{StaticPodOperatorClient: c.operatorClient}
	c.operatorClient = client
	for range 3 {
		require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	}
	require.Equal(t, 1, client.writes, "unchanged failure and phase must not enqueue more status writes")
	_, status, _, err := client.GetOperatorState()
	require.NoError(t, err)
	progressing := v1helpers.FindOperatorCondition(status.Conditions, "TNFUpdateSetupJobProgressing")
	require.Equal(t, operatorv1.ConditionFalse, progressing.Status)
	require.Equal(t, "Backoff", progressing.Reason)
	degraded := v1helpers.FindOperatorCondition(status.Conditions, "TNFUpdateSetupJobDegraded")
	require.Equal(t, operatorv1.ConditionTrue, degraded.Status)
	require.Equal(t, "JobFailed", degraded.Reason)
}

func TestGenerationCreateFailureIsThrottledAcrossRestart(t *testing.T) {
	ctx := context.Background()
	c, syncCtx := generationManager(t)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	creates := []string{}
	c.kubeClient.(*fake.Clientset).PrependReactor("create", "jobs", func(action clienttesting.Action) (bool, runtime.Object, error) {
		creates = append(creates, action.(clienttesting.CreateAction).GetObject().(*batchv1.Job).Name)
		return true, nil, fmt.Errorf("create unavailable")
	})
	require.ErrorContains(t, c.reconcileGeneration(ctx, syncCtx), "create unavailable")
	c = &pacemakerLifecycleManager{kubeClient: c.kubeClient, operatorClient: c.operatorClient, controlPlaneNodeInformer: c.controlPlaneNodeInformer, pacemakerInformer: c.pacemakerInformer}
	for range 3 {
		require.NoError(t, c.reconcileGeneration(ctx, syncCtx), "reservation events must respect the persisted delay")
	}
	require.Equal(t, []string{generation.JobName(1, 1)}, creates)
	records, err := generation.Records(ctx, c.kubeClient)
	require.NoError(t, err)
	state, err := readExecution(&records[0])
	require.NoError(t, err)
	state.CreateAfter = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	_, err = c.saveExecution(ctx, &records[0], state, false)
	require.NoError(t, err)
	require.ErrorContains(t, c.reconcileGeneration(ctx, syncCtx), "create unavailable")
	require.Equal(t, []string{generation.JobName(1, 1), generation.JobName(1, 2)}, creates, "ambiguous creates must never reuse a reserved name")
}

func TestGenerationKeepsEligibleRunningExecutor(t *testing.T) {
	ctx := context.Background()
	c, syncCtx := generationManager(t)
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	node, err := c.kubeClient.CoreV1().Nodes().Get(ctx, "master-1", metav1.GetOptions{})
	require.NoError(t, err)
	node.Status.Conditions[0].Status = corev1.ConditionFalse
	_, err = c.kubeClient.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.controlPlaneNodeInformer.GetIndexer().Update(node))
	require.NoError(t, c.reconcileGeneration(ctx, syncCtx))
	_, err = c.kubeClient.BatchV1().Jobs(generation.Namespace).Get(ctx, generation.JobName(1, 1), metav1.GetOptions{})
	require.NoError(t, err, "the executor is still eligible; a peer's readiness change must not interrupt its repair")
}
