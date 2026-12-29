package feedback

import "teda/internal/decision"

// SupportsConfusionScorer reports whether a registration enables a local model score.
func SupportsConfusionScorer(version string) bool {
	return confusionScorerProvider(version) != ""
}

// ConfusionScorerMatches prevents scores from different models sharing a feedback scope.
func ConfusionScorerMatches(version, provider, model string) bool {
	return provider == confusionScorerProvider(version) && decision.IsLocalGeneralModel(provider, model)
}

func confusionScorerProvider(version string) string {
	switch version {
	case "valen-confusion-v1":
		return "valen"
	default:
		return ""
	}
}
