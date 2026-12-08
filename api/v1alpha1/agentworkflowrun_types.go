/*
Copyright 2026.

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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AgentWorkflowRunStageStatus tracks the status of a single stage within
// a workflow run.
type AgentWorkflowRunStageStatus struct {
	// Name is the stage name, matching a stage in the AgentWorkflow.
	Name string `json:"name"`

	// Phase is the current phase of this stage.
	Phase AgentRunPhase `json:"phase"`

	// AgentRunName is the name of the AgentRun CR created for this stage.
	// +optional
	AgentRunName string `json:"agentRunName,omitempty"`

	// The following fields snapshot the stage definition captured from
	// the AgentWorkflow at initialization time (#87). The controller
	// executes from this snapshot, not the live workflow spec, so a
	// mid-run edit to the workflow cannot change stages already planned.

	// AgentRef is the snapshotted Agent name for this stage.
	// +optional
	AgentRef string `json:"agentRef,omitempty"`

	// Instructions is the snapshotted stage instruction text.
	// +optional
	Instructions string `json:"instructions,omitempty"`

	// Execution is the snapshotted stage execution override.
	// +optional
	Execution *ExecutionSpec `json:"execution,omitempty"`
}

// AgentWorkflowRunSpec defines the desired state of an AgentWorkflowRun.
// The spec is immutable once created — delete and recreate to change values.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type AgentWorkflowRunSpec struct {
	// WorkflowRef is the name of the AgentWorkflow CR to execute.
	// +kubebuilder:validation:MinLength=1
	WorkflowRef string `json:"workflowRef"`

	// Gateway selects the Gateway (provider/model combination) for all
	// stages. Individual stages may override this selection in the future.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Gateway string `json:"gateway,omitempty"`

	// Params supplies values for Agent parameters across all stages.
	// +optional
	// +listType=map
	// +listMapKey=name
	Params []ParamValue `json:"params,omitempty"`

	// Env is a list of additional environment variables to set across
	// all stages. Passed through to each AgentRun's Sandbox unchanged.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// EnvFrom is a list of sources to populate environment variables
	// across all stages. Passed through to each AgentRun's Sandbox.
	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// FileMounts attaches Secrets or ConfigMaps as read-only files across
	// all stages. Passed through to each stage's AgentRun unchanged and
	// validated there against the controller-managed mounts.
	// +optional
	// +listType=map
	// +listMapKey=mountPath
	FileMounts []FileMount `json:"fileMounts,omitempty"`

	// TTLSecondsAfterFinished limits the lifetime of an AgentWorkflowRun that
	// has reached a terminal phase (Succeeded or Failed), mirroring Job's
	// ttlSecondsAfterFinished. When set, the controller deletes the run this
	// many seconds after it finished — cascading to the child AgentRuns it
	// owns via owner references — so terminal runs do not accumulate. Zero
	// deletes as soon as the run finishes. When unset, the run is kept until
	// deleted manually, unless the controller is configured with a default TTL.
	// +optional
	// +kubebuilder:validation:Minimum=0
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`

	// Recording controls whether this workflow's stages are recorded
	// (ADR 0024). The controller copies it onto every stage AgentRun it
	// creates. Unset records every stage when the controller has a sink
	// configured.
	// +optional
	Recording *RecordingSpec `json:"recording,omitempty"`
}

// AgentWorkflowRunStatus defines the observed state of an AgentWorkflowRun.
type AgentWorkflowRunStatus struct {
	// Phase is the current phase of the overall workflow run.
	// +kubebuilder:default=Pending
	// +optional
	Phase AgentRunPhase `json:"phase,omitempty"`

	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// CurrentStage is the name of the currently executing stage.
	// +optional
	CurrentStage string `json:"currentStage,omitempty"`

	// Stages tracks the status of each stage, and snapshots each stage's
	// definition at initialization time (#87).
	// +optional
	// +listType=map
	// +listMapKey=name
	Stages []AgentWorkflowRunStageStatus `json:"stages,omitempty"`

	// Guide snapshots the AgentWorkflow guide at initialization time, so
	// mid-run edits do not change it for stages still to run (#87).
	// +optional
	Guide string `json:"guide,omitempty"`

	// Params snapshots the AgentWorkflow's workflow-level parameter
	// declarations at initialization time, so coercion of the run's
	// supplied values stays stable across a mid-run workflow edit (#87).
	// +optional
	// +listType=map
	// +listMapKey=name
	Params []Param `json:"params,omitempty"`

	// StartTime is the time the workflow run started.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// CompletionTime is the time the workflow run finished.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// Conditions represent the latest available observations of the
	// AgentWorkflowRun's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=awr
// +kubebuilder:printcolumn:name="Workflow",type=string,JSONPath=`.spec.workflowRef`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Current Stage",type=string,JSONPath=`.status.currentStage`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AgentWorkflowRun is a request to execute an AgentWorkflow. It references
// an AgentWorkflow and carries generic parameters. The controller orchestrates
// execution: creates an AgentRun per stage, manages cross-stage handoff via
// committed files on a shared target branch.
type AgentWorkflowRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentWorkflowRunSpec   `json:"spec,omitempty"`
	Status AgentWorkflowRunStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentWorkflowRunList contains a list of AgentWorkflowRun.
type AgentWorkflowRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentWorkflowRun `json:"items"`
}
