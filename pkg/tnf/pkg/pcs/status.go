package pcs

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	"github.com/openshift/cluster-etcd-operator/pkg/tnf/pkg/exec"
	"github.com/openshift/cluster-etcd-operator/pkg/tnf/pkg/tools"
)

const (
	// DefaultResourceWaitTimeout is the maximum time to wait for a stonith resource to reach the started state.
	DefaultResourceWaitTimeout = 2 * time.Minute
	// EtcdClusterIdleWait is the pcs status wait duration after updating the etcd resource.
	EtcdClusterIdleWait  = "5min"
	resourcePollInterval = 2 * time.Second
)

// WaitForClusterIdle waits until Pacemaker has no pending actions, up to timeout.
// timeout is a pcs duration string such as "2min" or "5min".
func WaitForClusterIdle(ctx context.Context, timeout string) error {
	cmd := fmt.Sprintf("/usr/sbin/pcs status wait %s", timeout)
	stdOut, stdErr, err := exec.Execute(ctx, cmd)
	if err != nil {
		return fmt.Errorf("pcs status wait failed: stdout=%s stderr=%s: %w", tools.RedactPasswords(stdOut), tools.RedactPasswords(stdErr), err)
	}
	return nil
}

// IsResourceStarted reports whether pcs considers the resource started.
// pcs status query prints "True"/"False" and exits non-zero when the predicate is false.
func IsResourceStarted(ctx context.Context, resourceID string) (bool, error) {
	return isResourceStarted(ctx, resourceID, exec.Execute)
}

func isResourceStarted(ctx context.Context, resourceID string, execute func(context.Context, string) (string, string, error)) (bool, error) {
	cmd := fmt.Sprintf("/usr/sbin/pcs status query resource %s is-state started", resourceID)
	stdOut, stdErr, err := execute(ctx, cmd)
	out := strings.TrimSpace(stdOut)
	if err != nil {
		// Predicate false typically returns a non-zero exit with "False" on stdout.
		if strings.EqualFold(out, "False") {
			return false, nil
		}
		return false, fmt.Errorf("pcs status query resource %s failed: stdout=%s stderr=%s: %w", resourceID, tools.RedactPasswords(stdOut), tools.RedactPasswords(stdErr), err)
	}
	return strings.EqualFold(out, "True"), nil
}

// WaitForResourceStarted polls until the resource is started or timeout elapses.
// Unlike pcs status wait, this does not require the whole cluster to be idle, so
// unrelated pending actions (e.g. etcd start/stop) do not block stonith verification.
func WaitForResourceStarted(ctx context.Context, resourceID string, timeout time.Duration) error {
	return waitForResourceStarted(ctx, resourceID, resourcePollInterval, timeout, exec.Execute)
}

func waitForResourceStarted(ctx context.Context, resourceID string, pollInterval, timeout time.Duration, execute func(context.Context, string) (string, string, error)) error {
	klog.Infof("Waiting up to %s for resource %s to be started", timeout, resourceID)
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, func(pollCtx context.Context) (bool, error) {
		if err := pollCtx.Err(); err != nil {
			return false, err
		}
		started, err := isResourceStarted(pollCtx, resourceID, execute)
		if err == nil && started {
			klog.Infof("Resource %s is started", resourceID)
			return true, nil
		}
		if pollErr := pollCtx.Err(); pollErr != nil {
			return false, pollErr
		}
		if err != nil {
			lastErr = err
			return false, nil
		}
		lastErr = fmt.Errorf("resource %s is not started yet", resourceID)
		return false, nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if lastErr != nil {
			return fmt.Errorf("timed out waiting for resource %s to start: %w (last error: %v)", resourceID, err, lastErr)
		}
		return fmt.Errorf("timed out waiting for resource %s to start: %w", resourceID, err)
	}
	return nil
}
