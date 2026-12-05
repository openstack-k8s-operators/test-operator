/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package functional_test

import (
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2" //revive:disable:dot-imports
	. "github.com/onsi/gomega"    //revive:disable:dot-imports

	"github.com/openstack-k8s-operators/lib-common/modules/common/condition"

	//revive:disable-next-line:dot-imports
	. "github.com/openstack-k8s-operators/lib-common/modules/common/test/helpers"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	testv1 "github.com/openstack-k8s-operators/test-operator/api/v1beta1"
)

var _ = Describe("Tempest controller", func() {
	var tempestName types.NamespacedName

	BeforeEach(func() {
		tempestName = types.NamespacedName{
			Name:      "tempest-tests",
			Namespace: namespace,
		}
	})

	DescribeTable("Missing Openstack resources should set InputReady to false",
		func(createResource func()) {
			createResource()
			DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, GetDefaultTempestSpec()))

			th.ExpectCondition(
				tempestName,
				ConditionGetterFunc(TempestConditionGetter),
				condition.InputReadyCondition,
				corev1.ConditionFalse,
			)
		},
		Entry("when config map is missing", func() {
			_, secret := CreateCommonOpenstackResources(namespace)
			Expect(k8sClient.Create(ctx, secret)).Should(Succeed())
		}),
		Entry("when secret is missing", func() {
			cm, _ := CreateCommonOpenstackResources(namespace)
			Expect(k8sClient.Create(ctx, cm)).Should(Succeed())
		}),
	)

	When("A Tempest instance is created", func() {
		BeforeEach(func() {
			openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
			Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
			Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())
			DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, GetDefaultTempestSpec()))
		})

		It("initializes the status fields", func() {
			Eventually(func(g Gomega) {
				tempest := GetTempest(tempestName)
				g.Expect(tempest.Status.Conditions).To(HaveLen(8))
				g.Expect(tempest.Status.Hash).To(BeEmpty())
				g.Expect(tempest.Status.NetworkAttachments).To(BeEmpty())
			}, timeout*2, interval).Should(Succeed())
		})

		It("should have the Spec fields initialized", func() {
			tempest := GetTempest(tempestName)
			Expect(tempest.Spec.StorageClass).Should(Equal(DefaultStorageClass))
			Expect(tempest.Spec.TempestRun.IncludeList).ShouldNot(BeEmpty())
		})

		It("should have a finalizer", func() {
			Eventually(func() []string {
				return GetTempest(tempestName).Finalizers
			}, timeout, interval).Should(ContainElement("openstack.org/tempest"))
		})
	})

	When("All dependencies are ready", func() {
		var customDataConfigMapName string
		var envVarsConfigMapName string

		BeforeEach(func() {
			openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
			Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
			Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())
			DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, GetDefaultTempestSpec()))

			customDataConfigMapName = fmt.Sprintf("%s-custom-data-s0", tempestName.Name)
			envVarsConfigMapName = fmt.Sprintf("%s-env-vars-s0", tempestName.Name)
		})

		It("should have InputReady condition true", func() {
			th.ExpectCondition(
				tempestName,
				ConditionGetterFunc(TempestConditionGetter),
				condition.InputReadyCondition,
				corev1.ConditionTrue,
			)
		})

		It("should create a PVC for logs", func() {
			pvc := GetTestOperatorPVC(namespace, tempestName.Name)
			Expect(pvc.Name).ToNot(BeEmpty())
			Expect(*pvc.Spec.StorageClassName).To(Equal(DefaultStorageClass))
			Expect(pvc.Spec.AccessModes).To(ContainElement(corev1.ReadWriteOnce))
		})

		It("should create required ConfigMaps", func() {
			customDataCM := th.GetConfigMap(types.NamespacedName{
				Namespace: namespace,
				Name:      customDataConfigMapName,
			})
			Expect(customDataCM.Data).To(HaveKey("include.txt"))

			envVarsCM := th.GetConfigMap(types.NamespacedName{
				Namespace: namespace,
				Name:      envVarsConfigMapName,
			})
			Expect(envVarsCM.Data).NotTo(BeEmpty())
		})

		It("should create RBAC resources for Tempest", func() {
			saName := types.NamespacedName{
				Name:      "tempest-" + tempestName.Name,
				Namespace: namespace,
			}

			serviceAccount := th.GetServiceAccount(saName)
			Expect(serviceAccount.Name).To(Equal(saName.Name))

			roleName := types.NamespacedName{
				Name:      saName.Name + "-role",
				Namespace: namespace,
			}
			role := th.GetRole(roleName)
			Expect(role.Rules).To(Equal([]rbacv1.PolicyRule{{
				APIGroups:     []string{"security.openshift.io"},
				ResourceNames: []string{"nonroot-v2"},
				Resources:     []string{"securitycontextconstraints"},
				Verbs:         []string{"use"},
			}}))

			binding := th.GetRoleBinding(types.NamespacedName{
				Name:      saName.Name + "-rolebinding",
				Namespace: namespace,
			})
			Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "Role",
				Name:     roleName.Name,
			}))
			Expect(binding.Subjects).To(Equal([]rbacv1.Subject{{
				Kind:      "ServiceAccount",
				Name:      saName.Name,
				Namespace: namespace,
			}}))
			ownerUID := GetTempest(tempestName).UID
			for _, resource := range []client.Object{serviceAccount, role, binding} {
				Expect(resource.GetOwnerReferences()).To(HaveLen(1))
				Expect(resource.GetOwnerReferences()[0].UID).To(Equal(ownerUID))
			}

			pod := GetTestOperatorPod(namespace, tempestName.Name)
			Expect(pod.Spec.ServiceAccountName).To(Equal(saName.Name))

			for _, conditionType := range []condition.Type{
				condition.ServiceAccountReadyCondition,
				condition.RoleReadyCondition,
				condition.RoleBindingReadyCondition,
			} {
				th.ExpectCondition(
					tempestName,
					ConditionGetterFunc(TempestConditionGetter),
					conditionType,
					corev1.ConditionTrue,
				)
			}
		})

		It("should create a pod", func() {
			pod := GetTestOperatorPod(namespace, tempestName.Name)
			Expect(pod.Name).ToNot(BeEmpty())
		})

		It("marks Ready false when an input becomes invalid while a pod is running", func() {
			completedPod := GetTestOperatorPod(namespace, tempestName.Name)
			completedPod.Status.Phase = corev1.PodSucceeded
			Expect(k8sClient.Status().Update(ctx, completedPod)).To(Succeed())
			Eventually(func() bool {
				return GetTempest(tempestName).Status.Conditions.IsTrue(condition.ReadyCondition)
			}, timeout*10, interval).Should(BeTrue())

			tempest := GetTempest(tempestName)
			tempest.Spec.TempestRun.IncludeList += ".changed"
			Expect(k8sClient.Update(ctx, tempest)).To(Succeed())

			var runningPod corev1.Pod
			Eventually(func(g Gomega) {
				podList := &corev1.PodList{}
				g.Expect(k8sClient.List(ctx, podList, client.InNamespace(namespace), client.MatchingLabels{
					"instanceName": tempestName.Name,
					"operator":     "test-operator",
				})).To(Succeed())
				g.Expect(podList.Items).To(HaveLen(1))
				runningPod = podList.Items[0]
				g.Expect(runningPod.UID).NotTo(Equal(completedPod.UID))
			}, timeout*10, interval).Should(Succeed())

			runningPod.Status.Phase = corev1.PodRunning
			Expect(k8sClient.Status().Update(ctx, &runningPod)).To(Succeed())
			Eventually(func() bool {
				return GetTempest(tempestName).Status.Conditions.IsTrue(condition.ReadyCondition)
			}, timeout*10, interval).Should(BeTrue())

			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace,
				Name:      OpenStackConfigSecretName,
			}, secret)).To(Succeed())
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespace,
				Name:      runningPod.Name,
			}, &runningPod)).To(Succeed())
			runningPod.Annotations["test.openstack.org/reconcile-trigger"] = "input-removed"
			Expect(k8sClient.Update(ctx, &runningPod)).To(Succeed())

			Eventually(func() bool {
				conditions := GetTempest(tempestName).Status.Conditions
				return conditions.IsFalse(condition.InputReadyCondition) && conditions.IsFalse(condition.ReadyCondition)
			}, timeout*10, interval).Should(BeTrue())
			Expect(GetTestOperatorPod(namespace, tempestName.Name).Status.Phase).To(Equal(corev1.PodRunning))
		})

		It("restores config and network conditions while its pod is pending", func() {
			pod := GetTestOperatorPod(namespace, tempestName.Name)
			Eventually(func() bool {
				conditions := GetTempest(tempestName).Status.Conditions
				return conditions.IsTrue(condition.ServiceConfigReadyCondition) &&
					conditions.IsTrue(condition.NetworkAttachmentsReadyCondition)
			}, timeout*2, interval).Should(BeTrue())
			pod.Status.Phase = corev1.PodPending
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			// Retry on conflict: the controller patches the status on every reconcile.
			Eventually(func(g Gomega) {
				instance := GetTempest(tempestName)
				instance.Status.Conditions.MarkUnknown(condition.ServiceConfigReadyCondition, condition.InitReason, condition.ServiceConfigReadyInitMessage)
				instance.Status.Conditions.MarkUnknown(condition.NetworkAttachmentsReadyCondition, condition.InitReason, condition.NetworkAttachmentsReadyInitMessage)
				g.Expect(k8sClient.Status().Update(ctx, instance)).To(Succeed())
			}, timeout*2, interval).Should(Succeed())
			Eventually(func() []corev1.ConditionStatus {
				conditions := GetTempest(tempestName).Status.Conditions
				return []corev1.ConditionStatus{
					conditions.Get(condition.ServiceConfigReadyCondition).Status,
					conditions.Get(condition.NetworkAttachmentsReadyCondition).Status,
				}
			}, timeout*2, interval).Should(Equal([]corev1.ConditionStatus{corev1.ConditionTrue, corev1.ConditionTrue}))
		})
	})

	DescribeTable("Pod SCC request leaves its service account on nonroot-v2",
		func(privileged bool, expectedSCC string, finalPhase corev1.PodPhase) {
			openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
			Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
			Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())

			spec := GetDefaultTempestSpec()
			spec["privileged"] = privileged
			DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))

			roleName := types.NamespacedName{
				Name:      "tempest-" + tempestName.Name + "-role",
				Namespace: namespace,
			}
			role := th.GetRole(roleName)
			Expect(role.Rules).To(Equal([]rbacv1.PolicyRule{{
				APIGroups:     []string{"security.openshift.io"},
				ResourceNames: []string{"nonroot-v2"},
				Resources:     []string{"securitycontextconstraints"},
				Verbs:         []string{"use"},
			}}))

			pod := GetTestOperatorPod(namespace, tempestName.Name)
			Expect(pod.Spec.ServiceAccountName).To(Equal("tempest-" + tempestName.Name))
			Expect(pod.Annotations).To(HaveKeyWithValue("openshift.io/required-scc", expectedSCC))

			if finalPhase != "" {
				pod.Status.Phase = finalPhase
				Expect(k8sClient.Status().Update(ctx, pod)).Should(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, roleName, role)).Should(Succeed())
					g.Expect(role.Rules).To(Equal([]rbacv1.PolicyRule{{
						APIGroups:     []string{"security.openshift.io"},
						ResourceNames: []string{"nonroot-v2"},
						Resources:     []string{"securitycontextconstraints"},
						Verbs:         []string{"use"},
					}}))
				}, timeout*10, interval).Should(Succeed())
				th.GetServiceAccount(types.NamespacedName{Name: pod.Spec.ServiceAccountName, Namespace: namespace})
				th.GetRoleBinding(types.NamespacedName{Name: pod.Spec.ServiceAccountName + "-rolebinding", Namespace: namespace})
				Eventually(func() bool {
					return GetTempest(tempestName).Status.Conditions.IsTrue(condition.DeploymentReadyCondition)
				}, timeout*10, interval).Should(BeTrue())
			}
		},
		Entry("without privileged access", false, "nonroot-v2", corev1.PodPhase("")),
		Entry("after a successful privileged Pod", true, "privileged", corev1.PodSucceeded),
		Entry("after a failed privileged Pod", true, "privileged", corev1.PodFailed),
	)

	DescribeTable("workflow privileged setting selects the SCC",
		func(basePrivileged, stepPrivileged bool, expectedSCC string) {
			openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
			Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
			Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())

			spec := GetDefaultTempestWorkflowSpec()
			spec["privileged"] = basePrivileged
			spec["workflow"].([]map[string]any)[0]["privileged"] = stepPrivileged
			DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))

			role := th.GetRole(types.NamespacedName{Name: "tempest-" + tempestName.Name + "-role", Namespace: namespace})
			Expect(role.Rules).To(Equal([]rbacv1.PolicyRule{{
				APIGroups:     []string{"security.openshift.io"},
				ResourceNames: []string{"nonroot-v2"},
				Resources:     []string{"securitycontextconstraints"},
				Verbs:         []string{"use"},
			}}))
			pod := GetTestOperatorPod(namespace, tempestName.Name)
			Expect(pod.Annotations).To(HaveKeyWithValue("openshift.io/required-scc", expectedSCC))
			Expect(*pod.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation).To(Equal(stepPrivileged))
		},
		Entry("enables privileged access", false, true, "privileged"),
		Entry("disables privileged access", true, false, "nonroot-v2"),
	)

	When("Tempest is created with network attachments", func() {
		var networkAttachmentName = "ctlplane"

		BeforeEach(func() {
			openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
			Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
			Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())

			nad := th.CreateNetworkAttachmentDefinition(types.NamespacedName{
				Namespace: namespace,
				Name:      networkAttachmentName,
			})
			DeferCleanup(th.DeleteInstance, nad)

			spec := GetDefaultTempestSpec()
			spec["networkAttachments"] = []string{networkAttachmentName}
			DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
		})

		It("should add network annotation to pod", func() {
			pod := GetTestOperatorPod(namespace, tempestName.Name)
			Expect(pod.Annotations).To(HaveKey("k8s.v1.cni.cncf.io/networks"))
			Expect(pod.Annotations["k8s.v1.cni.cncf.io/networks"]).To(ContainSubstring(networkAttachmentName))
		})
	})

	When("Tempest is created with non-existent network attachments", func() {
		BeforeEach(func() {
			openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
			Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
			Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())

			spec := GetDefaultTempestSpec()
			spec["networkAttachments"] = []string{"non-existent-nad"}
			DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
		})

		It("should set NetworkAttachmentsReady to false", func() {
			th.ExpectCondition(
				tempestName,
				ConditionGetterFunc(TempestConditionGetter),
				condition.NetworkAttachmentsReadyCondition,
				corev1.ConditionFalse,
			)
		})
	})

	When("A Tempest instance is created with extraRPMs", func() {
		It("accepts the CR when privileged mode is enabled", func() {
			spec := GetDefaultTempestSpec()
			spec["tempestRun"].(map[string]any)["extraRPMs"] = []string{
				"https://example.com/test.rpm",
			}
			spec["privileged"] = true
			DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))

			tempest := GetTempest(tempestName)
			Expect(tempest.Spec.Privileged).To(BeTrue())
			Expect(tempest.Spec.TempestRun.ExtraRPMs).To(HaveLen(1))
		})
	})

	Context("extraMounts", func() {
		BeforeEach(func() {
			openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
			Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
			Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())

			testOperatorConfigMap := CreateTestOperatorConfigMap(namespace)
			Expect(k8sClient.Create(ctx, testOperatorConfigMap)).Should(Succeed())
		})

		When("Tempest is created with extraMounts", func() {
			BeforeEach(func() {
				CreateExtraConfigMap(namespace, ExtraConfigMapName)

				spec := GetDefaultTempestSpec()
				spec["extraMounts"] = BuildExtraMountsSpec("Tempest",
					GetDefaultConfigMapExtraMount())

				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
			})

			It("should add extra volume and volumeMount to the pod", func() {
				pod := GetTestOperatorPod(namespace, tempestName.Name)
				ExpectPodHasConfigMapVolume(pod, ExtraConfigVolName, ExtraConfigMapName)
				ExpectPodHasVolumeMount(pod, ExtraConfigVolName, ExtraConfigMountPath)
			})
		})

		When("Tempest is created with Secret as the source of extraMount", func() {
			BeforeEach(func() {
				CreateExtraSecret(namespace, ExtraSecretName)

				spec := GetDefaultTempestSpec()
				spec["extraMounts"] = BuildExtraMountsSpec("Tempest",
					GetDefaultSecretExtraMount())

				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
			})

			It("should add secret based extra volume and volumeMount to the pod", func() {
				pod := GetTestOperatorPod(namespace, tempestName.Name)
				ExpectPodHasSecretVolume(pod, ExtraSecretVolName, ExtraSecretName)
				ExpectPodHasVolumeMount(pod, ExtraSecretVolName, ExtraSecretMountPath)
			})
		})

		When("Tempest is created with multiple extraMounts configmap and secret", func() {
			BeforeEach(func() {
				CreateExtraConfigMap(namespace, ExtraConfigMapName)
				CreateExtraSecret(namespace, ExtraSecretName)

				spec := GetDefaultTempestSpec()
				spec["extraMounts"] = BuildExtraMountsSpec("Tempest",
					GetDefaultConfigMapExtraMount(),
					GetDefaultSecretExtraMount(),
				)

				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
			})

			It("should add all extra volumes and volumeMounts to the pod", func() {
				pod := GetTestOperatorPod(namespace, tempestName.Name)
				ExpectPodHasConfigMapVolume(pod, ExtraConfigVolName, ExtraConfigMapName)
				ExpectPodHasSecretVolume(pod, ExtraSecretVolName, ExtraSecretName)
				ExpectPodHasVolumeMount(pod, ExtraConfigVolName, ExtraConfigMountPath)
				ExpectPodHasVolumeMount(pod, ExtraSecretVolName, ExtraSecretMountPath)
			})
		})

		When("Tempest is created with no propagation field", func() {
			BeforeEach(func() {
				CreateExtraConfigMap(namespace, ExtraConfigMapName)

				spec := GetDefaultTempestSpec()
				spec["extraMounts"] = BuildExtraMountsSpec("",
					GetDefaultConfigMapExtraMount())

				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
			})

			It("should add extra volume and volumeMount when propagation is omitted", func() {
				pod := GetTestOperatorPod(namespace, tempestName.Name)
				ExpectPodHasConfigMapVolume(pod, ExtraConfigVolName, ExtraConfigMapName)
				ExpectPodHasVolumeMount(pod, ExtraConfigVolName, ExtraConfigMountPath)
			})
		})

		When("Tempest created with extraMounts is using the wrong propagation type", func() {
			BeforeEach(func() {
				CreateExtraConfigMap(namespace, ExtraConfigMapName)

				spec := GetDefaultTempestSpec()
				spec["extraMounts"] = BuildExtraMountsSpec("HorizonTest",
					GetDefaultConfigMapExtraMount())

				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
			})

			It("should not add extra volume and volumeMount to the pod", func() {
				pod := GetTestOperatorPod(namespace, tempestName.Name)
				ExpectPodNotHasVolume(pod, ExtraConfigVolName)
				ExpectPodNotHasVolumeMount(pod, ExtraConfigVolName)
			})
		})
	})

	Context("workflow", func() {
		When("is created", func() {
			BeforeEach(func() {
				openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
				Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
				Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())
				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, GetDefaultTempestWorkflowSpec()))
			})

			It("creates resources with workflow step name", func() {
				customDataCM := th.GetConfigMap(types.NamespacedName{
					Namespace: namespace,
					Name:      fmt.Sprintf("%s-custom-data-s0", tempestName.Name),
				})
				Expect(customDataCM.Data).To(HaveKey("include.txt"))

				envVarsCM := th.GetConfigMap(types.NamespacedName{
					Namespace: namespace,
					Name:      fmt.Sprintf("%s-env-vars-s0", tempestName.Name),
				})
				Expect(envVarsCM.Data).NotTo(BeEmpty())
			})

			It("creates PVC with workflow step name", func() {
				pvc := GetTestOperatorPVC(namespace, tempestName.Name)
				Expect(pvc.Name).To(ContainSubstring(tempestName.Name + "-0-"))
			})

			It("creates pod with workflow step name", func() {
				pod := GetTestOperatorPod(namespace, tempestName.Name)
				spec := GetDefaultTempestWorkflowSpec()
				workflow := spec["workflow"].([]map[string]any)
				stepName := workflow[0]["stepName"].(string)
				Expect(pod.Name).To(Equal(tempestName.Name + "-s00-" + stepName))
			})
		})

		When("overrides spec defaults", func() {
			BeforeEach(func() {
				openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
				Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
				Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())
				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, GetDefaultTempestWorkflowSpec()))
			})

			It("workflow tempestRun values take precedence", func() {
				customDataCM := th.GetConfigMap(types.NamespacedName{
					Namespace: namespace,
					Name:      fmt.Sprintf("%s-custom-data-s0", tempestName.Name),
				})
				Expect(customDataCM.Data["include.txt"]).To(ContainSubstring("tempest.api.compute.*"))
				Expect(customDataCM.Data["include.txt"]).NotTo(ContainSubstring("tempest.api.identity.v3.*"))
			})

			It("workflow tempestconfRun values take precedence", func() {
				envVarsCM := th.GetConfigMap(types.NamespacedName{
					Namespace: namespace,
					Name:      fmt.Sprintf("%s-env-vars-s0", tempestName.Name),
				})
				Expect(envVarsCM.Data["TEMPESTCONF_NETWORK_ID"]).To(Equal("workflow-network-id"))
				Expect(envVarsCM.Data["TEMPESTCONF_NETWORK_ID"]).NotTo(Equal("spec-network-id"))
			})
		})

		When("inherits from spec defaults", func() {
			BeforeEach(func() {
				openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
				Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
				Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())

				spec := GetDefaultTempestWorkflowSpec()
				workflow := spec["workflow"].([]map[string]any)
				delete(workflow[0], "tempestRun")
				delete(workflow[0], "tempestconfRun")
				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
			})

			It("uses spec-level values when workflow step omits them", func() {
				customDataCM := th.GetConfigMap(types.NamespacedName{
					Namespace: namespace,
					Name:      fmt.Sprintf("%s-custom-data-s0", tempestName.Name),
				})
				Expect(customDataCM.Data["include.txt"]).To(ContainSubstring("tempest.api.identity.v3.*"))

				envVarsCM := th.GetConfigMap(types.NamespacedName{
					Namespace: namespace,
					Name:      fmt.Sprintf("%s-env-vars-s0", tempestName.Name),
				})
				Expect(envVarsCM.Data["TEMPESTCONF_NETWORK_ID"]).To(Equal("spec-network-id"))
			})
		})

		When("with multiple workflow steps", func() {
			BeforeEach(func() {
				openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
				Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
				Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())
				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, GetDefaultTempestWorkflowSpec()))
			})

			It("creates second pod after first pod succeeds", func() {
				firstPod := GetTestOperatorPod(namespace, tempestName.Name)
				Expect(firstPod.Name).To(Equal(tempestName.Name + "-s00-first-step"))

				firstPod.Status.Phase = corev1.PodSucceeded
				Expect(k8sClient.Status().Update(ctx, firstPod)).Should(Succeed())

				Eventually(func(g Gomega) {
					podList := &corev1.PodList{}
					listOpts := []client.ListOption{
						client.InNamespace(namespace),
						client.MatchingLabels{
							"instanceName": tempestName.Name,
							"operator":     "test-operator",
							"workflowStep": "1",
						},
					}
					g.Expect(k8sClient.List(ctx, podList, listOpts...)).Should(Succeed())
					g.Expect(podList.Items).To(HaveLen(1))
					g.Expect(podList.Items[0].Name).To(Equal(tempestName.Name + "-s01-second-step"))

					customDataCM := th.GetConfigMap(types.NamespacedName{
						Namespace: namespace,
						Name:      fmt.Sprintf("%s-custom-data-s1", tempestName.Name),
					})
					g.Expect(customDataCM.Data["include.txt"]).To(ContainSubstring("tempest.api.network.*"))

					envVarsCM := th.GetConfigMap(types.NamespacedName{
						Namespace: namespace,
						Name:      fmt.Sprintf("%s-env-vars-s1", tempestName.Name),
					})
					g.Expect(envVarsCM.Data["TEMPESTCONF_NETWORK_ID"]).To(Equal("spec-network-id"))
				}, timeout, interval).Should(Succeed())
			})
		})

		When("with networkAttachments", func() {
			var networkAttachmentName = "ctlplane"

			BeforeEach(func() {
				openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
				Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
				Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())

				nad := th.CreateNetworkAttachmentDefinition(types.NamespacedName{
					Namespace: namespace,
					Name:      networkAttachmentName,
				})
				DeferCleanup(th.DeleteInstance, nad)

				spec := GetDefaultTempestWorkflowSpec()
				workflow := spec["workflow"].([]map[string]any)
				workflow[0]["networkAttachments"] = []string{networkAttachmentName}
				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
			})

			It("adds network annotation to workflow pod", func() {
				pod := GetTestOperatorPod(namespace, tempestName.Name)
				Expect(pod.Annotations).To(HaveKey("k8s.v1.cni.cncf.io/networks"))
				Expect(pod.Annotations["k8s.v1.cni.cncf.io/networks"]).To(ContainSubstring(networkAttachmentName))
			})
		})

		When("with non-existent networkAttachments", func() {
			BeforeEach(func() {
				openstackConfigMap, openstackSecret := CreateCommonOpenstackResources(namespace)
				Expect(k8sClient.Create(ctx, openstackConfigMap)).Should(Succeed())
				Expect(k8sClient.Create(ctx, openstackSecret)).Should(Succeed())

				spec := GetDefaultTempestWorkflowSpec()
				workflow := spec["workflow"].([]map[string]any)
				workflow[0]["networkAttachments"] = []string{"non-existent-nad"}
				DeferCleanup(th.DeleteInstance, CreateTempest(tempestName, spec))
			})

			It("should set NetworkAttachmentsReady to false", func() {
				th.ExpectCondition(
					tempestName,
					ConditionGetterFunc(TempestConditionGetter),
					condition.NetworkAttachmentsReadyCondition,
					corev1.ConditionFalse,
				)
			})
		})
	})
})

var _ = Describe("Tempest webhook", func() {
	var tempestName types.NamespacedName
	var webhookClient client.Client
	var warnings *admissionWarnings

	BeforeEach(func() {
		tempestName = types.NamespacedName{
			Name:      "tempest-tests",
			Namespace: namespace,
		}
		webhookClient, warnings = NewWebhookClient()
	})

	Context("defaulting", func() {
		When("the CR is created without a container image", func() {
			It("defaults the tempest container image", func() {
				obj, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, GetDefaultTempestSpec())
				Expect(err).To(Succeed())
				DeferCleanup(th.DeleteInstance, obj)

				Expect(GetTempest(tempestName).Spec.ContainerImage).To(
					Equal(testv1.DefaultTempestContainerImageURL))
			})
		})

		When("the CR is created without tempestconfRun", func() {
			It("defaults tempestconfRun create to true", func() {
				obj, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, GetDefaultTempestSpec())
				Expect(err).To(Succeed())
				DeferCleanup(th.DeleteInstance, obj)

				Expect(GetTempest(tempestName).Spec.TempestconfRun.Create).To(BeTrue())
			})
		})
	})

	Context("validation", func() {
		It("rejects a CR name that exceeds the DNS label limit", func() {
			tempestName.Name = strings.Repeat("t", validation.DNS1123LabelMaxLength)

			_, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, GetDefaultTempestSpec())
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("exceeds the maximum"))
		})

		It("rejects a workflow step whose pod name exceeds the DNS label limit", func() {
			spec := GetDefaultTempestSpec()
			stepNameLen := validation.DNS1123LabelMaxLength - len(tempestName.Name) - len("-s00-")
			spec["workflow"] = []map[string]any{{
				"stepName": strings.Repeat("s", stepNameLen),
			}}

			_, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, spec)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("exceeds the maximum"))
		})

		It("rejects debug mode combined with workflow", func() {
			spec := GetDefaultTempestSpec()
			spec["debug"] = true
			spec["workflow"] = []map[string]any{{"stepName": "debug-step"}}

			_, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, spec)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must be empty to run debug mode"))
		})

		It("rejects extraRPMs without privileged mode", func() {
			spec := GetDefaultTempestSpec()
			spec["tempestRun"].(map[string]any)["extraRPMs"] = []string{"https://example.com/test.rpm"}

			_, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, spec)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("Privileged is required"))
		})
	})

	Context("warnings", func() {
		It("emits no warnings for a default CR", func() {
			obj, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, GetDefaultTempestSpec())
			Expect(err).To(Succeed())
			DeferCleanup(th.DeleteInstance, obj)

			Expect(*warnings).To(BeEmpty())
		})

		It("warns when privileged mode is enabled", func() {
			spec := GetDefaultTempestSpec()
			spec["privileged"] = true
			obj, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, spec)
			Expect(err).To(Succeed())
			DeferCleanup(th.DeleteInstance, obj)

			Expect(*warnings).To(HaveLen(1))
		})

		It("emits an additional warning for a privileged workflow without SELinuxLevel", func() {
			spec := GetDefaultTempestSpec()
			spec["privileged"] = true
			spec["workflow"] = []map[string]any{{"stepName": "first-step"}}
			obj, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, spec)
			Expect(err).To(Succeed())
			DeferCleanup(th.DeleteInstance, obj)

			Expect(*warnings).To(HaveLen(2))
		})

		It("warns when the spec is updated", func() {
			obj, err := CreateWithWebhookClient(webhookClient, "Tempest", tempestName, GetDefaultTempestSpec())
			Expect(err).To(Succeed())
			DeferCleanup(th.DeleteInstance, obj)
			Expect(*warnings).To(BeEmpty())

			Eventually(func(g Gomega) {
				instance := GetTempest(tempestName)
				instance.Spec.TempestRun.IncludeList += ".changed"
				g.Expect(webhookClient.Update(ctx, instance)).To(Succeed())
			}, timeout, interval).Should(Succeed())
			Expect(*warnings).ToNot(BeEmpty())
		})
	})
})
