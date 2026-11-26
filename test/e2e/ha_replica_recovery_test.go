//go:build ha

// Copyright 2026 The Sigstore Authors.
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

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive
	. "github.com/onsi/gomega"    //nolint:revive
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const replicaRecoveryDeployment = "model-validation-controller-manager"

func runReplicaRecoveryKubectl(ctx context.Context, args ...string) ([]byte, error) {
	commandCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args = append(args, "--request-timeout=15s")
	output, err := exec.CommandContext(commandCtx, "kubectl", args...).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("kubectl %v: %w: %s", args, err, output)
	}
	return output, nil
}

func getReplicaRecoveryDeployment(ctx context.Context) (appsv1.Deployment, error) {
	var deployment appsv1.Deployment
	output, err := runReplicaRecoveryKubectl(ctx, "get", "deployment", replicaRecoveryDeployment,
		"-n", operatorNamespace, "-o", "json")
	if err != nil {
		return deployment, err
	}
	err = json.Unmarshal(output, &deployment)
	return deployment, err
}

func readyReplicaRecoveryPods(ctx context.Context, replicas int32) ([]corev1.Pod, error) {
	deployment, err := getReplicaRecoveryDeployment(ctx)
	if err != nil {
		return nil, err
	}
	status := deployment.Status
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != replicas ||
		status.ObservedGeneration < deployment.Generation || status.Replicas != replicas ||
		status.UpdatedReplicas != replicas || status.ReadyReplicas != replicas || status.AvailableReplicas != replicas {
		return nil, fmt.Errorf("deployment has not converged to %d ready replicas: %+v", replicas, status)
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return nil, err
	}
	if selector.Empty() {
		return nil, fmt.Errorf("manager deployment has an empty pod selector")
	}
	output, err := runReplicaRecoveryKubectl(ctx, "get", "pods", "-n", operatorNamespace,
		"-l", selector.String(), "-o", "json")
	if err != nil {
		return nil, err
	}
	var pods corev1.PodList
	if err := json.Unmarshal(output, &pods); err != nil {
		return nil, err
	}
	if len(pods.Items) != int(replicas) {
		return nil, fmt.Errorf("expected %d manager pods including terminating pods, got %d", replicas, len(pods.Items))
	}
	for _, pod := range pods.Items {
		ready := false
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if !ready || pod.DeletionTimestamp != nil || pod.UID == "" {
			return nil, fmt.Errorf("manager pod %s is not a live ready replica", pod.Name)
		}
	}
	return pods.Items, nil
}

var _ = Describe("HA replica recovery", Serial, func() {
	It("restores two ready manager replicas after one is deleted", func(ctx SpecContext) {
		deployment, err := getReplicaRecoveryDeployment(ctx)
		Expect(err).NotTo(HaveOccurred())
		originalReplicas := int32(1)
		if deployment.Spec.Replicas != nil {
			originalReplicas = *deployment.Spec.Replicas
		}

		// Ginkgo supplies a fresh cleanup context even if the spec times out.
		DeferCleanup(func(cleanupCtx SpecContext) {
			_, restoreErr := runReplicaRecoveryKubectl(cleanupCtx, "scale", "deployment", replicaRecoveryDeployment,
				"-n", operatorNamespace, fmt.Sprintf("--replicas=%d", originalReplicas))
			Expect(restoreErr).NotTo(HaveOccurred())
			Eventually(func() error {
				_, readyErr := readyReplicaRecoveryPods(cleanupCtx, originalReplicas)
				return readyErr
			}, 2*time.Minute, time.Second).Should(Succeed(), "restore the original manager replica count")
		}, NodeTimeout(3*time.Minute))

		By("scaling the manager to two replicas")
		_, err = runReplicaRecoveryKubectl(ctx, "scale", "deployment", replicaRecoveryDeployment,
			"-n", operatorNamespace, "--replicas=2")
		Expect(err).NotTo(HaveOccurred())
		var before []corev1.Pod
		Eventually(func() error {
			var readyErr error
			before, readyErr = readyReplicaRecoveryPods(ctx, 2)
			return readyErr
		}, 2*time.Minute, time.Second).Should(Succeed())
		Expect(before[0].UID).NotTo(Equal(before[1].UID))

		By("deleting one manager replica")
		_, err = runReplicaRecoveryKubectl(ctx, "delete", "pod", before[0].Name,
			"-n", operatorNamespace, "--wait=false")
		Expect(err).NotTo(HaveOccurred())

		By("waiting for a replacement alongside the surviving replica")
		Eventually(func(g Gomega) {
			after, readyErr := readyReplicaRecoveryPods(ctx, 2)
			g.Expect(readyErr).NotTo(HaveOccurred())
			g.Expect(after).NotTo(ContainElement(HaveField("UID", before[0].UID)))
			g.Expect(after).To(ContainElement(HaveField("UID", before[1].UID)))
		}, 2*time.Minute, time.Second).Should(Succeed())
	}, SpecTimeout(7*time.Minute))
})
