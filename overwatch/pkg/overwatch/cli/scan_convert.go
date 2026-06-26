package cli

import (
	overwatchv1 "github.com/ngicks/go-overwatch/overwatch/pkg/api/gen/proto/go/overwatch/v1"
	"github.com/ngicks/go-overwatch/overwatch/pkg/overwatch/scan"
)

// ObservationToProto converts a scan.Observation to the proto Observation
// message.
func ObservationToProto(obs scan.Observation) *overwatchv1.Observation {
	return &overwatchv1.Observation{
		Path: obs.Path,
		Stat: StatInfoToProto(obs.Stat),
	}
}

// ScanItemToScanResponse converts a single scan.Item to a ScanResponse.
// Observations are wrapped as a single-item ObservationBatch; callers that
// want batching should use [ScanResponseWriter] instead.
func ScanItemToScanResponse(it scan.Item) *overwatchv1.ScanResponse {
	switch it.Kind {
	case scan.ItemKindObservation:
		return &overwatchv1.ScanResponse{
			Item: &overwatchv1.ScanResponse_Batch{
				Batch: &overwatchv1.ObservationBatch{
					Observations: []*overwatchv1.Observation{
						ObservationToProto(it.Observation),
					},
				},
			},
		}
	case scan.ItemKindCursor:
		return &overwatchv1.ScanResponse{
			Item: &overwatchv1.ScanResponse_Cursor{
				Cursor: &overwatchv1.ScanCursor{Cursor: it.Cursor.Bytes},
			},
		}
	case scan.ItemKindDone:
		return &overwatchv1.ScanResponse{
			Item: &overwatchv1.ScanResponse_Done{
				Done: &overwatchv1.ScanDone{
					DirsVisited:     it.Done.DirsVisited,
					EntriesObserved: it.Done.EntriesObserved,
				},
			},
		}
	default:
		// Unknown kind — return an empty done as a safe fallback.
		return &overwatchv1.ScanResponse{
			Item: &overwatchv1.ScanResponse_Done{
				Done: &overwatchv1.ScanDone{},
			},
		}
	}
}
