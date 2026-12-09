package loki

import "github.com/PNU-IoT-Term/Backend_log/internal/config"

// Schema holds every label name that depends on the OpenShift Logging data
// model. When the model changes, only this file changes.
type Schema struct {
	Name string
	// Stream labels for namespace and pod.
	NamespaceLabel string
	PodLabel       string
	// Envelope is true when the stored line is a JSON envelope whose
	// "message" field holds the application's own line (ViaQ).
	Envelope bool
	// FallbackLevelLabels are consulted, in order, when the application
	// line carries no level of its own (stream labels, structured metadata
	// or values extracted from the envelope).
	FallbackLevelLabels []string
}

// Labels added by the query pipeline (see query.go).
const (
	labelAppLine     = "app_line"
	labelEnvLevel    = "env_level"
	labelAppLevel    = "app_level"
	labelAppSeverity = "app_severity"
	labelAppStatus   = "app_status"
	labelAppRID      = "app_rid"
)

// ViaQ is the default OpenShift Logging data model.
var ViaQ = Schema{
	Name:                config.SchemaViaQ,
	NamespaceLabel:      "kubernetes_namespace_name",
	PodLabel:            "kubernetes_pod_name",
	Envelope:            true,
	FallbackLevelLabels: []string{labelEnvLevel, "level"},
}

// OTel is the OpenTelemetry data model (OpenShift Logging 6.x, dataModel: Otel).
var OTel = Schema{
	Name:                config.SchemaOTel,
	NamespaceLabel:      "k8s_namespace_name",
	PodLabel:            "k8s_pod_name",
	Envelope:            false,
	FallbackLevelLabels: []string{"severity_text", "detected_level", "level"},
}

// SchemaByName returns the schema for config.LokiSchema.
func SchemaByName(name string) Schema {
	if name == config.SchemaOTel {
		return OTel
	}
	return ViaQ
}
