package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/teamopt/backend/internal/mlclient"
)

const (
	backgroundMLTimeout  = 60 * time.Second
	backgroundJobTimeout = 130 * time.Second
	briefSaveTimeout     = 5 * time.Second
)

var ErrBriefExtractionBusy = errors.New("all background brief extraction slots are busy")

func (s *WorkflowService) StartBriefExtraction(ctx context.Context, input BriefInput) (*BriefRecord, error) {
	select {
	case s.briefJobs <- struct{}{}:
	default:
		return nil, ErrBriefExtractionBusy
	}
	record := s.newBrief(input, "extracting")
	saveCtx, cancel := context.WithTimeout(ctx, briefSaveTimeout)
	err := s.saveBrief(saveCtx, record)
	cancel()
	if err != nil {
		<-s.briefJobs
		return nil, err
	}
	go s.finishBriefExtraction(context.WithoutCancel(ctx), *record)
	return record, nil
}

func (s *WorkflowService) finishBriefExtraction(ctx context.Context, record BriefRecord) {
	defer func() { <-s.briefJobs }()
	extractCtx, cancel := context.WithTimeout(ctx, backgroundJobTimeout)
	outcome, err := s.extractBrief(extractCtx, &record, backgroundMLTimeout, s.ml.ExtractInBackground)
	cancel()
	if err != nil {
		record.Status = "failed"
		record.ReasonCodes = []string{extractionFailureReason(outcome)}
	}
	saveCtx, cancel := context.WithTimeout(ctx, briefSaveTimeout)
	defer cancel()
	if err := s.saveBrief(saveCtx, &record); err != nil {
		slog.ErrorContext(ctx, "save brief extraction result", "brief_id", record.BriefID, "error", err)
	}
}

func extractionFailureReason(outcome mlclient.Outcome) string {
	switch outcome.Status {
	case mlclient.StatusTimeout:
		return "ML_TIMEOUT"
	case mlclient.StatusSchemaInvalid:
		return "ML_SCHEMA_INVALID"
	default:
		return "ML_UNAVAILABLE"
	}
}

func briefWithCurrentStatus(record *BriefRecord) *BriefRecord {
	// A worker interrupted by process exit cannot leave a brief polling forever.
	if record.Status == "extracting" && time.Since(record.CreatedAt) > backgroundJobTimeout+2*briefSaveTimeout {
		failed := *record
		failed.Status = "failed"
		failed.ReasonCodes = []string{"ML_TIMEOUT"}
		return &failed
	}
	return record
}

func (b *BriefRecord) requirementsReady() bool {
	switch b.Status {
	case "extracted", "needs_review", "confirmed":
		return true
	default:
		return false
	}
}
