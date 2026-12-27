// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package workflow

import (
	"context"
	"encoding/json"
	"fmt"

	apiextschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	openritidevv1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
	"github.com/openriti-platform/openriti/internal/limits"
	"github.com/openriti-platform/openriti/internal/validation/component"
	"github.com/openriti-platform/openriti/internal/validation/cost"
	"github.com/openriti-platform/openriti/internal/validation/schemautil"
	workflowvalidation "github.com/openriti-platform/openriti/internal/validation/workflow"
	webhookutil "github.com/openriti-platform/openriti/internal/webhook"
)

// nolint:unused
// log is for logging in this package.
var workflowlog = logf.Log.WithName("workflow-resource")

// SetupWorkflowWebhookWithManager registers the webhook for Workflow in the manager.
func SetupWorkflowWebhookWithManager(mgr ctrl.Manager, opts ...cost.Option) error {
	return ctrl.NewWebhookManagedBy(mgr, &openritidevv1alpha1.Workflow{}).
		WithCustomValidator(NewValidator(opts...)).
		WithCustomDefaulter(&Defaulter{}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-openriti-dev-v1alpha1-workflow,mutating=false,failurePolicy=fail,sideEffects=None,groups=openriti.dev,resources=workflows,verbs=create;update,versions=v1alpha1,name=vworkflow-v1alpha1.kb.io,admissionReviewVersions=v1

// Validator validates Workflow resources
// +kubebuilder:object:generate=false
type Validator struct {
	costChecker *cost.WebhookCostChecker
}

// NewValidator constructs a Validator configured with the given cost options.
func NewValidator(opts ...cost.Option) *Validator {
	return &Validator{
		costChecker: cost.NewWebhookCostChecker(opts...),
	}
}

var _ webhook.CustomValidator = &Validator{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type Workflow.
func (v *Validator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	wf, ok := obj.(*openritidevv1alpha1.Workflow)
	if !ok {
		return nil, fmt.Errorf("expected a Workflow object but got %T", obj)
	}
	workflowlog.Info("Validation for Workflow upon creation", "name", wf.GetName())

	// WorkflowRun parameters are not validated against platform schemaDefaults, so keep defaults disabled here.
	paramSchema, boundWarnings, allErrs := ValidateWorkflowSpecWithSchema(wf.Spec.RunTemplate, wf.Spec.Resources, wf.Spec.ExternalRefs, wf.Spec.Parameters, limits.DefaultSchemaDefaults())

	if len(allErrs) > 0 {
		return nil, apierrors.NewInvalid(wf.GroupVersionKind().GroupKind(), wf.GetName(), allErrs)
	}

	costWarnings, err := v.costChecker.CheckCreate(ctx, "Workflow", wf.GetName(),
		func(opts ...cost.Option) (cost.TemplateEstimate, error) {
			return workflowvalidation.Estimate(wf.Spec, paramSchema, opts...)
		})
	return append(boundWarnings, costWarnings...), err
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type Workflow.
func (v *Validator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	var paramSchema *apiextschema.Structural
	return webhookutil.ValidateTemplateUpdate(ctx, oldObj, newObj, webhookutil.TemplateUpdateHooks[*openritidevv1alpha1.Workflow, openritidevv1alpha1.WorkflowSpec]{
		Kind:    "Workflow",
		Checker: v.costChecker,
		SpecOf:  func(wf *openritidevv1alpha1.Workflow) openritidevv1alpha1.WorkflowSpec { return wf.Spec },
		ValidateNew: func(newWf *openritidevv1alpha1.Workflow) (admission.Warnings, field.ErrorList) {
			workflowlog.Info("Validation for Workflow upon update", "name", newWf.GetName())
			var boundWarnings admission.Warnings
			var allErrs field.ErrorList
			// WorkflowRun parameters are not validated against platform schemaDefaults, so keep defaults disabled here.
			paramSchema, boundWarnings, allErrs = ValidateWorkflowSpecWithSchema(newWf.Spec.RunTemplate, newWf.Spec.Resources, newWf.Spec.ExternalRefs, newWf.Spec.Parameters, limits.DefaultSchemaDefaults())
			return boundWarnings, allErrs
		},
		EstimateOld: func(oldWf *openritidevv1alpha1.Workflow, opts ...cost.Option) (cost.TemplateEstimate, error) {
			oldParamSchema, _, err := schemautil.ExtractSchemasStrict(oldWf.Spec.Parameters, nil, limits.DefaultSchemaDefaults())
			if err != nil {
				return cost.TemplateEstimate{}, err
			}
			return workflowvalidation.Estimate(oldWf.Spec, oldParamSchema, opts...)
		},
		EstimateNew: func(newWf *openritidevv1alpha1.Workflow, opts ...cost.Option) (cost.TemplateEstimate, error) {
			return workflowvalidation.Estimate(newWf.Spec, paramSchema, opts...)
		},
	})
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type Workflow.
func (v *Validator) ValidateDelete(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	wf, ok := obj.(*openritidevv1alpha1.Workflow)
	if !ok {
		return nil, fmt.Errorf("expected a Workflow object but got %T", obj)
	}
	workflowlog.Info("Validation for Workflow upon deletion", "name", wf.GetName())

	return nil, nil
}

// +kubebuilder:webhook:path=/mutate-openriti-dev-v1alpha1-workflow,mutating=true,failurePolicy=fail,sideEffects=None,groups=openriti.dev,resources=workflows,verbs=create;update,versions=v1alpha1,name=mworkflow-v1alpha1.kb.io,admissionReviewVersions=v1

// Defaulter sets defaults on Workflow resources
// +kubebuilder:object:generate=false
type Defaulter struct{}

var _ webhook.CustomDefaulter = &Defaulter{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type Workflow.
func (d *Defaulter) Default(_ context.Context, obj runtime.Object) error {
	wf, ok := obj.(*openritidevv1alpha1.Workflow)
	if !ok {
		return fmt.Errorf("expected a Workflow object but got %T", obj)
	}
	// Never mutate or reject terminating objects so finalizer removal always succeeds.
	if !wf.DeletionTimestamp.IsZero() {
		return nil
	}
	workflowlog.Info("Defaulting for Workflow", "name", wf.GetName())

	return InjectServiceAccountName(wf.Spec.RunTemplate)
}

// ValidateWorkflowSpec performs all validation for a Workflow or ClusterWorkflow spec.
// Exported for reuse by the ClusterWorkflow webhook.
func ValidateWorkflowSpec(
	runTemplate *runtime.RawExtension,
	resources []openritidevv1alpha1.WorkflowResource,
	externalRefs []openritidevv1alpha1.ExternalRef,
	parameters *openritidevv1alpha1.SchemaSection,
) field.ErrorList {
	_, _, errs := ValidateWorkflowSpecWithSchema(runTemplate, resources, externalRefs, parameters, limits.DefaultSchemaDefaults())
	return errs
}

// ValidateWorkflowSpecWithSchema performs validation and returns the structural parameters schema and bound warnings.
func ValidateWorkflowSpecWithSchema(
	runTemplate *runtime.RawExtension,
	resources []openritidevv1alpha1.WorkflowResource,
	externalRefs []openritidevv1alpha1.ExternalRef,
	parameters *openritidevv1alpha1.SchemaSection,
	schemaDefaults limits.SchemaDefaults,
) (*apiextschema.Structural, admission.Warnings, field.ErrorList) {
	allErrs := field.ErrorList{}
	var paramSchema *apiextschema.Structural
	var boundWarnings admission.Warnings

	// Validate runTemplate structure and namespace
	runTemplatePath := field.NewPath("spec", "runTemplate")
	if runTemplate != nil {
		_, errs := component.ValidateResourceTemplateStructure(*runTemplate, runTemplatePath)
		allErrs = append(allErrs, errs...)

		allErrs = append(allErrs, validateTemplateNamespace(*runTemplate, runTemplatePath)...)
	}

	// Validate resources
	resourcesPath := field.NewPath("spec", "resources")
	resourceIDs := make(map[string]int)
	for i, res := range resources {
		resPath := resourcesPath.Index(i)
		templatePath := resPath.Child("template")

		// Validate resource ID uniqueness
		if prevIdx, exists := resourceIDs[res.ID]; exists {
			allErrs = append(allErrs, field.Duplicate(
				resPath.Child("id"),
				fmt.Sprintf("resource id %q is already used at index %d", res.ID, prevIdx),
			))
		}
		resourceIDs[res.ID] = i

		// Validate resource template structure and namespace
		if res.Template != nil {
			_, errs := component.ValidateResourceTemplateStructure(*res.Template, templatePath)
			allErrs = append(allErrs, errs...)

			allErrs = append(allErrs, validateTemplateNamespace(*res.Template, templatePath)...)
		}
	}

	// Validate externalRef ID uniqueness
	externalRefIDs := make(map[string]int)
	externalRefsPath := field.NewPath("spec", "externalRefs")
	for i, ref := range externalRefs {
		if prevIdx, exists := externalRefIDs[ref.ID]; exists {
			allErrs = append(allErrs, field.Duplicate(
				externalRefsPath.Index(i).Child("id"),
				fmt.Sprintf("externalRef id %q is already used at index %d", ref.ID, prevIdx),
			))
		}
		externalRefIDs[ref.ID] = i
	}

	// Validate parameters schema
	var schemaErrs field.ErrorList
	if parameters != nil {
		paramSchema, _, boundWarnings, schemaErrs = schemautil.ExtractAndValidateSchemas(parameters, nil, field.NewPath("spec"), schemaDefaults)
		allErrs = append(allErrs, schemaErrs...)
	}

	// Validate CEL syntax and types whenever the parameters schema is absent, empty/null,
	// or parsed into a structural schema (only skip if schema parsing itself failed completely).
	if paramSchema != nil || len(schemaErrs) == 0 {
		allErrs = append(allErrs, workflowvalidation.ValidateWorkflowCEL(
			runTemplate, resources, externalRefs, paramSchema, field.NewPath("spec"),
		)...)
	}

	return paramSchema, boundWarnings, allErrs
}

// templateMetadata is used to extract metadata.namespace from a raw template
type templateMetadata struct {
	Metadata struct {
		Namespace string `json:"namespace"`
	} `json:"metadata"`
}

// validateTemplateNamespace validates that the template's metadata.namespace is "${metadata.namespace}".
func validateTemplateNamespace(template runtime.RawExtension, fieldPath *field.Path) field.ErrorList {
	allErrs := field.ErrorList{}

	if len(template.Raw) == 0 {
		return allErrs
	}

	var meta templateMetadata
	if err := json.Unmarshal(template.Raw, &meta); err != nil {
		// Structure validation already reports parse errors
		return allErrs
	}

	namespacePath := fieldPath.Child("metadata", "namespace")
	if meta.Metadata.Namespace == "" {
		allErrs = append(allErrs, field.Required(
			namespacePath,
			"metadata.namespace is required and must be set to \"${metadata.namespace}\"",
		))
	} else if meta.Metadata.Namespace != "${metadata.namespace}" {
		allErrs = append(allErrs, field.Invalid(
			namespacePath,
			meta.Metadata.Namespace,
			"metadata.namespace must be set to \"${metadata.namespace}\"",
		))
	}

	return allErrs
}

// InjectServiceAccountName sets spec.serviceAccountName to "workflow-sa" in the runTemplate.
// Exported for reuse by the ClusterWorkflow webhook.
func InjectServiceAccountName(runTemplate *runtime.RawExtension) error {
	if runTemplate == nil || len(runTemplate.Raw) == 0 {
		return nil
	}

	var raw map[string]any
	if err := json.Unmarshal(runTemplate.Raw, &raw); err != nil {
		return fmt.Errorf("failed to unmarshal runTemplate: %w", err)
	}

	var spec map[string]any
	if v, exists := raw["spec"]; exists {
		var ok bool
		spec, ok = v.(map[string]any)
		if !ok {
			return fmt.Errorf("failed to default runTemplate: spec is %T, expected object", v)
		}
	} else {
		spec = make(map[string]any)
		raw["spec"] = spec
	}

	if existing, ok := spec["serviceAccountName"].(string); ok && existing == "workflow-sa" {
		// Preserve original Raw bytes when already defaulted so metadata-only updates
		// keep DeepEqual(old.Spec, new.Spec) true.
		return nil
	}

	spec["serviceAccountName"] = "workflow-sa"

	data, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("failed to marshal runTemplate: %w", err)
	}

	runTemplate.Raw = data
	return nil
}
