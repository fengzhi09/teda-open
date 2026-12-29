package backend

import (
	"slices"

	"teda/internal/goalcheck"
	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

func domainRequiredChecks(checks []uiprotocol.BoardRequiredCheck) []goalcheck.RequiredCheck {
	return mapUIRecords(checks, func(check uiprotocol.BoardRequiredCheck) goalcheck.RequiredCheck {
		return goalcheck.RequiredCheck(check)
	})
}

func protocolRequiredChecks(checks []goalcheck.RequiredCheck) []uiprotocol.BoardRequiredCheck {
	return mapUIRecords(checks, func(check goalcheck.RequiredCheck) uiprotocol.BoardRequiredCheck {
		return uiprotocol.BoardRequiredCheck(check)
	})
}

func protocolRequiredEvidence(byVerifier map[string][]goalcheck.RequiredCheck) map[string][]uiprotocol.BoardRequiredCheck {
	if byVerifier == nil {
		return nil
	}
	out := make(map[string][]uiprotocol.BoardRequiredCheck, len(byVerifier))
	for ref, checks := range byVerifier {
		out[ref] = protocolRequiredChecks(checks)
	}
	return out
}

func protocolFitQueries(queries []presales.FitQueryEvidence) []uiprotocol.PresalesFitQueryEvidence {
	return mapUIRecords(queries, func(query presales.FitQueryEvidence) uiprotocol.PresalesFitQueryEvidence {
		return uiprotocol.PresalesFitQueryEvidence{
			ID: query.ID, Purpose: query.Purpose, Revision: query.Revision, AsOf: query.AsOf,
			Observations: mapUIRecords(query.Observations, func(obs presales.FitObservation) uiprotocol.PresalesFitObservation {
				out := uiprotocol.PresalesFitObservation{
					Style: obs.Style, Color: obs.Color, Size: obs.Size, SKU: obs.SKU, Receipt: obs.Receipt,
					Guide: obs.Guide, GuideRevision: obs.GuideRevision, State: obs.State,
				}
				if obs.Band != nil {
					out.Band = &uiprotocol.PresalesFitBand{Chest: slices.Clone(obs.Band.Chest), Waist: slices.Clone(obs.Band.Waist)}
				}
				return out
			}),
		}
	})
}

// Preserve the difference between null and an empty array for required lists.
func mapUIRecords[In, Out any](in []In, fn func(In) Out) []Out {
	if in == nil {
		return nil
	}
	out := make([]Out, len(in))
	for i, value := range in {
		out[i] = fn(value)
	}
	return out
}
