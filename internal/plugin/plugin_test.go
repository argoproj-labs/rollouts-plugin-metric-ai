package plugin

import (
	"encoding/json"
	"testing"

	v1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
)

func TestRun_ParsesConfigAndReturnsResult(t *testing.T) {
	p := &RpcPlugin{}
	analysisRun := &v1alpha1.AnalysisRun{}
	analysisRun.Name = "test-analysis"
	analysisRun.Namespace = "default"

	cfg := aiConfig{AgentURL: "http://localhost:8080"}
	b, _ := json.Marshal(cfg)

	metric := v1alpha1.Metric{
		Name: "ai-test",
		Provider: v1alpha1.MetricProvider{
			Plugin: map[string]json.RawMessage{
				"argoproj-labs/metric-ai": b,
			},
		},
	}

	// Override agent analysis call to avoid external dependency
	old := analyzeWithAgent
	analyzeWithAgent = func(namespace, rolloutName, stableSelector, canarySelector, agentURL, extraPrompt, githubUrl, baseBranch string, pauseOnUncertainty bool, uncertaintyThreshold int) (string, AIAnalysisResult, error) {
		return `{"text":"ok","promote":true,"confidence":100}`, AIAnalysisResult{Text: "ok", Promote: true, Confidence: 100}, nil
	}
	t.Cleanup(func() { analyzeWithAgent = old })

	measurement := p.Run(analysisRun, metric)
	if measurement.Phase != v1alpha1.AnalysisPhaseSuccessful {
		t.Fatalf("expected successful, got %s with message: %s", measurement.Phase, measurement.Message)
	}
	if measurement.Value != "1.00" {
		t.Fatalf("expected value '1.00' (confidence 100%%), got '%s'", measurement.Value)
	}
	// Verify confidence is stored in metadata
	if measurement.Metadata["confidence"] != "100" {
		t.Fatalf("expected confidence '100', got '%s'", measurement.Metadata["confidence"])
	}
}

func TestRun_FailureMarksMeasurementFailed(t *testing.T) {
	p := &RpcPlugin{}
	analysisRun := &v1alpha1.AnalysisRun{}
	analysisRun.Name = "test-analysis"
	analysisRun.Namespace = "default"

	cfg := aiConfig{
		AgentURL: "http://localhost:8080",
	}
	b, _ := json.Marshal(cfg)

	metric := v1alpha1.Metric{
		Name: "ai-test",
		Provider: v1alpha1.MetricProvider{
			Plugin: map[string]json.RawMessage{
				"argoproj-labs/metric-ai": b,
			},
		},
	}

	// Override agent analysis call to return failure
	old := analyzeWithAgent
	analyzeWithAgent = func(namespace, rolloutName, stableSelector, canarySelector, agentURL, extraPrompt, githubUrl, baseBranch string, pauseOnUncertainty bool, uncertaintyThreshold int) (string, AIAnalysisResult, error) {
		return `{"text":"canary is bad","promote":false,"confidence":90}`, AIAnalysisResult{Text: "canary is bad", Promote: false, Confidence: 90}, nil
	}
	t.Cleanup(func() { analyzeWithAgent = old })

	measurement := p.Run(analysisRun, metric)
	if measurement.Phase != v1alpha1.AnalysisPhaseFailed {
		t.Fatalf("expected failed, got %s", measurement.Phase)
	}
	if measurement.Value != "0" {
		t.Fatalf("expected value '0', got '%s'", measurement.Value)
	}
}

func TestRun_UncertaintyGatePassthrough(t *testing.T) {
	p := &RpcPlugin{}
	analysisRun := &v1alpha1.AnalysisRun{}
	analysisRun.Name = "test-analysis"
	analysisRun.Namespace = "default"

	cfg := aiConfig{
		AgentURL:             "http://localhost:8080",
		PauseOnUncertainty:   true,
		UncertaintyThreshold: 60,
	}
	b, _ := json.Marshal(cfg)

	metric := v1alpha1.Metric{
		Name: "ai-test",
		Provider: v1alpha1.MetricProvider{
			Plugin: map[string]json.RawMessage{
				"argoproj-labs/metric-ai": b,
			},
		},
	}

	var gotPause bool
	var gotThreshold int
	old := analyzeWithAgent
	analyzeWithAgent = func(namespace, rolloutName, stableSelector, canarySelector, agentURL, extraPrompt, githubUrl, baseBranch string, pauseOnUncertainty bool, uncertaintyThreshold int) (string, AIAnalysisResult, error) {
		gotPause = pauseOnUncertainty
		gotThreshold = uncertaintyThreshold
		return `{"text":"ok","promote":true,"confidence":55,"pausedRollout":"quarkus-demo"}`,
			AIAnalysisResult{Text: "ok", Promote: true, Confidence: 55, PausedRollout: "quarkus-demo"}, nil
	}
	t.Cleanup(func() { analyzeWithAgent = old })

	measurement := p.Run(analysisRun, metric)

	// The pause holds the rollout; the measurement itself stays successful
	if measurement.Phase != v1alpha1.AnalysisPhaseSuccessful {
		t.Fatalf("expected successful (pause holds, not abort), got %s", measurement.Phase)
	}
	if !gotPause || gotThreshold != 60 {
		t.Fatalf("expected gate settings to pass through, got pause=%v threshold=%d", gotPause, gotThreshold)
	}
	if measurement.Metadata["pausedRollout"] != "quarkus-demo" {
		t.Fatalf("expected pausedRollout metadata, got '%s'", measurement.Metadata["pausedRollout"])
	}
}

func TestRun_EvaluatesMetricConditions(t *testing.T) {
	tests := []struct {
		name             string
		successCondition string
		failureCondition string
		result           AIAnalysisResult
		wantPhase        v1alpha1.AnalysisPhase
	}{
		{
			name:             "promote above the success threshold",
			successCondition: "result > 0.90",
			result:           AIAnalysisResult{Promote: true, Confidence: 95},
			wantPhase:        v1alpha1.AnalysisPhaseSuccessful,
		},
		{
			name:             "promote below the success threshold",
			successCondition: "result > 0.90",
			result:           AIAnalysisResult{Promote: true, Confidence: 40},
			wantPhase:        v1alpha1.AnalysisPhaseFailed,
		},
		{
			name:             "rollback with a success condition",
			successCondition: "result > 0.50",
			result:           AIAnalysisResult{Promote: false, Confidence: 90},
			wantPhase:        v1alpha1.AnalysisPhaseFailed,
		},
		{
			name:             "failure condition only",
			failureCondition: "result < 0.50",
			result:           AIAnalysisResult{Promote: true, Confidence: 30},
			wantPhase:        v1alpha1.AnalysisPhaseFailed,
		},
		{
			name:             "neither condition matches",
			successCondition: "result > 0.90",
			failureCondition: "result < 0.50",
			result:           AIAnalysisResult{Promote: true, Confidence: 70},
			wantPhase:        v1alpha1.AnalysisPhaseInconclusive,
		},
		{
			name:             "uncertainty gate paused the rollout",
			successCondition: "result > 0.90",
			result:           AIAnalysisResult{Promote: true, Confidence: 40, PausedRollout: "quarkus-demo"},
			wantPhase:        v1alpha1.AnalysisPhaseSuccessful,
		},
		{
			name:             "invalid condition",
			successCondition: "result >",
			result:           AIAnalysisResult{Promote: true, Confidence: 95},
			wantPhase:        v1alpha1.AnalysisPhaseError,
		},
	}

	b, _ := json.Marshal(aiConfig{AgentURL: "http://localhost:8080"})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &RpcPlugin{}
			analysisRun := &v1alpha1.AnalysisRun{}
			analysisRun.Name = "test-analysis"
			analysisRun.Namespace = "default"
			metric := v1alpha1.Metric{
				Name:             "ai-test",
				SuccessCondition: tt.successCondition,
				FailureCondition: tt.failureCondition,
				Provider: v1alpha1.MetricProvider{
					Plugin: map[string]json.RawMessage{
						"argoproj-labs/metric-ai": b,
					},
				},
			}

			old := analyzeWithAgent
			analyzeWithAgent = func(namespace, rolloutName, stableSelector, canarySelector, agentURL, extraPrompt, githubUrl, baseBranch string, pauseOnUncertainty bool, uncertaintyThreshold int) (string, AIAnalysisResult, error) {
				return "{}", tt.result, nil
			}
			t.Cleanup(func() { analyzeWithAgent = old })

			measurement := p.Run(analysisRun, metric)
			if measurement.Phase != tt.wantPhase {
				t.Fatalf("expected %s, got %s with message: %s", tt.wantPhase, measurement.Phase, measurement.Message)
			}
		})
	}
}

func TestGetMetadata(t *testing.T) {
	p := &RpcPlugin{}

	cfg := aiConfig{
		AgentURL:    "http://localhost:8080",
		StableLabel: "app=stable",
		CanaryLabel: "app=canary",
	}
	b, _ := json.Marshal(cfg)

	metric := v1alpha1.Metric{
		Name: "ai-test",
		Provider: v1alpha1.MetricProvider{
			Plugin: map[string]json.RawMessage{
				"argoproj-labs/metric-ai": b,
			},
		},
	}

	metadata := p.GetMetadata(metric)

	if metadata["provider"] != ProviderType {
		t.Fatalf("expected provider %s, got %s", ProviderType, metadata["provider"])
	}
	if metadata["agentUrl"] != "http://localhost:8080" {
		t.Fatalf("expected agentUrl http://localhost:8080, got %s", metadata["agentUrl"])
	}
}

func TestType(t *testing.T) {
	p := &RpcPlugin{}
	if p.Type() != ProviderType {
		t.Fatalf("expected type %s, got %s", ProviderType, p.Type())
	}
}
