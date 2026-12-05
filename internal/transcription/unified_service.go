package transcription

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"quill/internal/database"
	"quill/internal/models"
	"quill/internal/repository"
	"quill/internal/sse"
	"quill/internal/transcription/interfaces"
	"quill/internal/transcription/pipeline"
	"quill/internal/transcription/registry"
	"quill/internal/webhook"
	"quill/pkg/binaries"
	"quill/pkg/logger"

	"golang.org/x/sync/errgroup"
)

const (
	ModelWhisperX              = "whisperx"
	ModelPyannote              = "pyannote"
	ModelParakeet              = "parakeet"
	ModelCanary                = "canary"
	ModelSortformer            = "sortformer"
	ModelOpenAI                = "openai_whisper"
	ModelVoxtral               = "voxtral"
	ModelDiarization31         = "pyannote/speaker-diarization-3.1"
	ModelDiarizationCommunity1 = "pyannote/speaker-diarization-community-1"
	FamilyNvidiaCanary         = "nvidia_canary"
	FamilyNvidiaParakeet       = "nvidia_parakeet"
	FamilyWhisper              = "whisper"
	FamilyOpenAI               = "openai"
	FamilyMistralVoxtral       = "mistral_voxtral"
	FamilyMLXWhisper           = "mlx_whisper"
	FamilyWhisperCpp           = "whisper_cpp"
	ModelMLXWhisper            = "mlx_whisper"
	ModelWhisperCpp            = "whisper_cpp"
	DiarizeSortformer          = "nvidia_sortformer"
	DiarizeSherpaOnnx          = "sherpa-onnx"
	ModelSherpaOnnx            = "sherpa-onnx"
	OutputFormatJSON           = "json"
)

func fullAudioInputForDiarization(preprocessed interfaces.AudioInput) (interfaces.AudioInput, bool) {
	originalPath := strings.TrimSpace(preprocessed.Metadata["vad_original_audio"])
	if originalPath == "" {
		return interfaces.AudioInput{}, false
	}

	fullInput := preprocessed
	fullInput.FilePath = originalPath
	fullInput.TempFilePath = originalPath
	if stat, err := os.Stat(originalPath); err == nil {
		fullInput.Size = stat.Size()
	}
	return fullInput, true
}

// UnifiedTranscriptionService provides a unified interface for all transcription and diarization models
type UnifiedTranscriptionService struct {
	registry              *registry.ModelRegistry
	preprocessors         map[string]interfaces.Preprocessor
	postprocessors        map[string]interfaces.Postprocessor
	tempDirectory         string
	outputDirectory       string
	audioStorageMode      AudioStorageMode
	envPath               string                 // Python environment root (for VAD, etc.)
	defaultModelIDs       map[string]string      // Default model IDs for each task type
	multiTrackTranscriber *MultiTrackTranscriber // For termination support
	jobRepo               repository.JobRepository
	webhookService        *webhook.Service
	broadcaster           *sse.Broadcaster
	postMaterializeHook   func(job *models.TranscriptionJob) // Called after successful artifact materialization
	markSelfWriteHook     func(metadataPath string)          // Called after writing metadata.json to prevent watcher re-import
}

// NewUnifiedTranscriptionService creates a new unified transcription service
func NewUnifiedTranscriptionService(jobRepo repository.JobRepository, tempDir, outputDir, envPath string, audioStorageMode ...AudioStorageMode) *UnifiedTranscriptionService {
	mode := AudioStorageCopy
	if len(audioStorageMode) > 0 {
		mode = NormalizeAudioStorageMode(string(audioStorageMode[0]))
	}
	return &UnifiedTranscriptionService{
		registry:         registry.GetRegistry(),
		preprocessors:    make(map[string]interfaces.Preprocessor),
		postprocessors:   make(map[string]interfaces.Postprocessor),
		tempDirectory:    tempDir,
		outputDirectory:  outputDir,
		audioStorageMode: mode,
		envPath:          envPath,
		defaultModelIDs: map[string]string{
			"transcription": ModelWhisperX,
			"diarization":   DiarizeSherpaOnnx, // was ModelPyannote
		},
		jobRepo:        jobRepo,
		webhookService: webhook.NewService(),
	}
}

// SetBroadcaster sets the SSE broadcaster for the service
func (u *UnifiedTranscriptionService) SetBroadcaster(b *sse.Broadcaster) {
	u.broadcaster = b
}

// SetPostMaterializeHook registers a callback invoked after transcription artifacts
// are successfully written to disk. Used for auto-publish to Obsidian.
func (u *UnifiedTranscriptionService) SetPostMaterializeHook(fn func(job *models.TranscriptionJob)) {
	u.postMaterializeHook = fn
}

// SetMarkSelfWriteHook registers a callback that marks a metadata.json write
// so the BundleWatcher skips re-importing it. Without this, watcher-triggered
// syncs can destructively overwrite summaries and notes.
func (u *UnifiedTranscriptionService) SetMarkSelfWriteHook(fn func(metadataPath string)) {
	u.markSelfWriteHook = fn
}

// Initialize prepares all registered models for use
func (u *UnifiedTranscriptionService) Initialize(ctx context.Context) error {
	logger.Info("Initializing unified transcription service")

	// Create necessary directories
	if err := os.MkdirAll(u.tempDirectory, 0755); err != nil {
		return fmt.Errorf("failed to create temp directory: %w", err)
	}
	if err := os.MkdirAll(u.outputDirectory, 0755); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}

	// Initialize all registered models
	if err := u.registry.InitializeModels(ctx); err != nil {
		return fmt.Errorf("failed to initialize models: %w", err)
	}

	logger.Info("Unified transcription service initialized successfully")
	return nil
}

// ProcessJob processes a transcription job using the new adapter architecture
//
//nolint:gocyclo // Complex orchestration required
func (u *UnifiedTranscriptionService) ProcessJob(ctx context.Context, jobID string) error {
	startTime := time.Now()
	logger.Info("Processing job with unified service", "job_id", jobID)

	// Get the job from database
	// Get the job from database
	job, err := u.jobRepo.FindWithAssociations(ctx, jobID)
	if err != nil {
		return fmt.Errorf("failed to get job: %w", err)
	}
	if job.Parameters.ModelFamily == "whisper" && job.Parameters.WhisperFullAudio && job.Parameters.VadPreprocess {
		return fmt.Errorf("full-audio Whisper decoding requires silence removal (vad_preprocess) to be disabled")
	}

	// Create execution record
	execution := &models.TranscriptionJobExecution{
		TranscriptionJobID: jobID,
		StartedAt:          startTime,
		ActualParameters:   job.Parameters,
		Status:             models.StatusProcessing,
	}

	if err := u.jobRepo.CreateExecution(ctx, execution); err != nil {
		return fmt.Errorf("failed to create execution record: %w", err)
	}

	// Broadcast initial processing status
	if u.broadcaster != nil {
		u.broadcaster.Broadcast(jobID, "job_update", map[string]interface{}{
			"job_id": jobID,
			"status": models.StatusProcessing,
		})
	}

	// Helper function to update execution status
	updateExecutionStatus := func(status models.JobStatus, errorMsg string) {
		completedAt := time.Now()
		execution.CompletedAt = &completedAt
		execution.Status = status
		execution.CalculateProcessingDuration()

		if errorMsg != "" {
			execution.ErrorMessage = &errorMsg
		}

		_ = u.jobRepo.UpdateExecution(ctx, execution)

		// Broadcast update via SSE
		if u.broadcaster != nil {
			u.broadcaster.Broadcast(jobID, "job_update", map[string]interface{}{
				"job_id": jobID,
				"status": status,
				"error":  errorMsg,
			})
		}

		// Trigger webhook if callback URL is present
		if job.Parameters.CallbackURL != nil && *job.Parameters.CallbackURL != "" {
			payload := webhook.WebhookPayload{
				JobID:        job.ID,
				Status:       status,
				AudioPath:    job.AudioPath,
				Transcript:   job.Transcript,
				Summary:      job.Summary,
				ErrorMessage: execution.ErrorMessage,
				CompletedAt:  completedAt,
				Metadata: map[string]interface{}{
					"model":        job.Parameters.Model,
					"model_family": job.Parameters.ModelFamily,
					"duration_ms":  execution.ProcessingDuration,
				},
			}

			// Send webhook asynchronously to not block the main process
			go func() {
				// Create a new context with timeout for the webhook
				webhookCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()

				if err := u.webhookService.SendWebhook(webhookCtx, *job.Parameters.CallbackURL, payload); err != nil {
					logger.Error("Failed to send webhook", "job_id", job.ID, "error", err)
				}
			}()
		}
	}

	// Check for multi-track processing
	if job.IsMultiTrack && job.Parameters.IsMultiTrackEnabled {
		logger.Info("Processing multi-track job", "job_id", jobID)
		if err := u.processMultiTrackJob(ctx, job); err != nil {
			errMsg := fmt.Sprintf("multi-track processing failed: %v", err)
			updateExecutionStatus(models.StatusFailed, errMsg)
			return fmt.Errorf("%s", errMsg)
		}
	} else {
		// Process single track
		if err := u.processSingleTrackJob(ctx, job); err != nil {
			errMsg := fmt.Sprintf("single-track processing failed: %v", err)
			updateExecutionStatus(models.StatusFailed, errMsg)
			return fmt.Errorf("%s", errMsg)
		}
	}

	// Success
	updateExecutionStatus(models.StatusCompleted, "")
	logger.Info("Job processed successfully", "job_id", jobID, "duration", time.Since(startTime))
	return nil
}

// processSingleTrackJob handles single audio file transcription
//
//nolint:gocyclo // Orchestrator function with multiple steps
func (u *UnifiedTranscriptionService) processSingleTrackJob(ctx context.Context, job *models.TranscriptionJob) error {
	logger.Info("Processing single-track job", "job_id", job.ID, "model_family", job.Parameters.ModelFamily)

	// Create processing context
	procCtx := interfaces.ProcessingContext{
		JobID:           job.ID,
		OutputDirectory: filepath.Join(u.outputDirectory, job.ID),
		TempDirectory:   u.tempDirectory,
		Metadata:        map[string]string{},
	}

	// Create output directory
	if err := os.MkdirAll(procCtx.OutputDirectory, 0755); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}

	processingAudioPath, cleanupProcessingAudio, err := u.stageReferenceAudio(ctx, job.AudioPath, job.ID)
	if err != nil {
		return fmt.Errorf("failed to stage referenced audio: %w", err)
	}
	defer cleanupProcessingAudio()

	// Create audio input
	audioInput, err := u.createAudioInput(processingAudioPath)
	if err != nil {
		return fmt.Errorf("failed to create audio input: %w", err)
	}

	// Determine models to use first
	transcriptionModelID, diarizationModelID, err := u.selectModels(job.Parameters)
	if err != nil {
		return fmt.Errorf("failed to select models: %w", err)
	}

	// Apply preprocessing to ensure audio is in correct format (mono 16kHz)
	var preprocessedInput interfaces.AudioInput
	var tempFilesToCleanup []string

	// Build a per-job pipeline to avoid accumulating preprocessors across jobs.
	jobPipeline := pipeline.NewProcessingPipeline()
	useOuterVAD := job.Parameters.VadPreprocess && !job.Parameters.WhisperFullAudio
	if useOuterVAD && u.envPath != "" {
		jobPipeline.RegisterPreprocessor(&pipeline.SileroVadPreprocessor{
			Enabled: true,
			EnvPath: filepath.Join(u.envPath, "silero-vad"),
		})
	}

	// Get model capabilities for preprocessing decisions
	var capabilities interfaces.ModelCapabilities
	if transcriptionModelID != "" {
		if adapter, err := u.registry.GetTranscriptionAdapter(transcriptionModelID); err == nil {
			capabilities = adapter.GetCapabilities()
		}
	} else if diarizationModelID != "" {
		if adapter, err := u.registry.GetDiarizationAdapter(diarizationModelID); err == nil {
			capabilities = adapter.GetCapabilities()
		}
	}

	// Apply preprocessing
	preprocessedInput, err = jobPipeline.ProcessAudio(ctx, audioInput, capabilities)
	if err != nil {
		if useOuterVAD {
			return fmt.Errorf("required VAD preprocessing failed: %w", err)
		}
		logger.Warn("Audio preprocessing failed, using original", "error", err)
		preprocessedInput = audioInput
	} else {
		// Track temporary file for cleanup if preprocessing created one
		if preprocessedInput.TempFilePath != "" && preprocessedInput.TempFilePath != audioInput.FilePath {
			tempFilesToCleanup = append(tempFilesToCleanup, preprocessedInput.TempFilePath)
			logger.Info("Audio preprocessing completed",
				"original", audioInput.FilePath,
				"converted", preprocessedInput.TempFilePath,
				"original_sr", audioInput.SampleRate,
				"converted_sr", preprocessedInput.SampleRate,
				"original_channels", audioInput.Channels,
				"converted_channels", preprocessedInput.Channels)
		}
		if originalPath := preprocessedInput.Metadata["vad_original_audio"]; originalPath != "" && originalPath != audioInput.FilePath {
			tempFilesToCleanup = append(tempFilesToCleanup, originalPath)
		}
		if manifestPath := preprocessedInput.Metadata["vad_manifest_path"]; manifestPath != "" {
			tempFilesToCleanup = append(tempFilesToCleanup, manifestPath)
		}
	}

	// Ensure cleanup of temporary files when function exits
	defer func() {
		for _, tempFile := range tempFilesToCleanup {
			if err := os.Remove(tempFile); err != nil {
				logger.Warn("Failed to clean up temporary file", "file", tempFile, "error", err)
			} else {
				logger.Info("Cleaned up temporary file", "file", tempFile)
			}
		}
	}()

	var transcriptResult *interfaces.TranscriptResult
	var diarizationResult *interfaces.DiarizationResult
	var diarizationErr error

	// Determine whether transcription and diarization can run in parallel.
	// Parallel execution is possible when diarization is a separate step
	// (i.e., not built into the transcription adapter like WhisperX+PyAnnote).
	needsSeparateDiarization := job.Parameters.Diarize && diarizationModelID != "" &&
		!u.transcriptionIncludesDiarization(transcriptionModelID, job.Parameters)
	canParallelize := transcriptionModelID != "" && needsSeparateDiarization

	// Resolve the audio input for diarization (original audio when VAD is active).
	diarizationInput := preprocessedInput
	if needsSeparateDiarization {
		if fullInput, ok := fullAudioInputForDiarization(preprocessedInput); ok {
			logger.Info("Using original audio for diarization (VAD was active)", "path", fullInput.FilePath)
			diarizationInput = fullInput
		}
	}

	if canParallelize {
		// --- Parallel path: transcription and diarization run concurrently ---
		logger.Info("Running transcription and diarization in parallel",
			"transcription_model", transcriptionModelID,
			"diarization_model", diarizationModelID)

		// Use errgroup WITHOUT derived context so that diarization failure
		// does not cancel transcription. Transcription is the critical path;
		// diarization is best-effort — a failure just means no speaker labels.
		var g errgroup.Group

		// Transcription goroutine
		g.Go(func() error {
			tAdapter, tErr := u.registry.GetTranscriptionAdapter(transcriptionModelID)
			if tErr != nil {
				return fmt.Errorf("failed to get transcription adapter: %w", tErr)
			}
			if !tAdapter.IsReady(ctx) {
				logger.Info("Preparing transcription model environment on demand", "model_id", transcriptionModelID)
				if pErr := tAdapter.PrepareEnvironment(ctx); pErr != nil {
					return fmt.Errorf("failed to prepare transcription model %s: %w", transcriptionModelID, pErr)
				}
			}
			params := u.convertParametersForModel(job.Parameters, transcriptionModelID)
			result, tErr := tAdapter.Transcribe(ctx, preprocessedInput, params, procCtx)
			if tErr != nil {
				return fmt.Errorf("transcription failed: %w", tErr)
			}
			// Remap timestamps if VAD was applied.
			if manifestPath, ok := preprocessedInput.Metadata["vad_manifest_path"]; ok && result != nil {
				manifest, mErr := pipeline.ParseVadManifest(manifestPath)
				if mErr != nil {
					logger.Warn("Failed to parse VAD manifest for timestamp remapping", "error", mErr)
				} else {
					result = pipeline.RemapTranscriptResult(result, manifest)
					logger.Info("Remapped transcription timestamps to original timeline",
						"segments", len(result.Segments))
				}
			}
			removeDecoderRepeats(result)
			transcriptResult = result
			return nil
		})

		// Diarization goroutine — best-effort, failure is non-fatal
		g.Go(func() error {
			logPath := filepath.Join(procCtx.OutputDirectory, "transcription.log")
			writeDiaLog := func(msg string) {
				if f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
					fmt.Fprintf(f, "\n[diarization] %s\n", msg)
					f.Close()
				}
			}

			dAdapter, dErr := u.registry.GetDiarizationAdapter(diarizationModelID)
			if dErr != nil {
				diarizationErr = fmt.Errorf("failed to get diarization adapter: %w", dErr)
				logger.Warn("Diarization skipped: adapter unavailable", "error", diarizationErr)
				writeDiaLog(fmt.Sprintf("ERROR: adapter unavailable: %v", dErr))
				return nil // non-fatal
			}
			if !dAdapter.IsReady(ctx) {
				logger.Info("Preparing diarization model environment on demand", "model_id", diarizationModelID)
				if pErr := dAdapter.PrepareEnvironment(ctx); pErr != nil {
					diarizationErr = fmt.Errorf("failed to prepare diarization model %s: %w", diarizationModelID, pErr)
					logger.Warn("Diarization skipped: environment setup failed", "error", diarizationErr)
					writeDiaLog(fmt.Sprintf("ERROR: environment setup failed: %v", pErr))
					return nil // non-fatal
				}
			}
			dParams := u.convertParametersForModel(job.Parameters, diarizationModelID)
			result, dErr := dAdapter.Diarize(ctx, diarizationInput, dParams, procCtx)
			diarizationResult = result
			if dErr != nil {
				diarizationErr = fmt.Errorf("diarization failed: %w", dErr)
				logger.Warn("Diarization failed, transcription will proceed without speaker labels", "error", diarizationErr)
				writeDiaLog(fmt.Sprintf("ERROR: diarization failed: %v", dErr))
				return nil // non-fatal
			}
			diarizationResult = result
			return nil
		})

		if err := g.Wait(); err != nil {
			return err
		}

		if diarizationErr != nil {
			logger.Warn("Proceeding without diarization results", "error", diarizationErr)
		}

		// Merge diarization results with transcription
		if transcriptResult != nil && diarizationResult != nil {
			transcriptResult = u.mergeDiarizationWithTranscription(transcriptResult, diarizationResult)
		}
	} else {
		// --- Sequential path: transcription first, then diarization ---

		// Perform transcription
		if transcriptionModelID != "" {
			logger.Info("Running transcription", "model_id", transcriptionModelID)
			transcriptionAdapter, tErr := u.registry.GetTranscriptionAdapter(transcriptionModelID)
			if tErr != nil {
				return fmt.Errorf("failed to get transcription adapter: %w", tErr)
			}
			if !transcriptionAdapter.IsReady(ctx) {
				logger.Info("Preparing transcription model environment on demand", "model_id", transcriptionModelID)
				if pErr := transcriptionAdapter.PrepareEnvironment(ctx); pErr != nil {
					return fmt.Errorf("failed to prepare transcription model %s: %w", transcriptionModelID, pErr)
				}
			}

			params := u.convertParametersForModel(job.Parameters, transcriptionModelID)
			transcriptResult, err = transcriptionAdapter.Transcribe(ctx, preprocessedInput, params, procCtx)
			if err != nil {
				return fmt.Errorf("transcription failed: %w", err)
			}

			// Remap timestamps if VAD preprocessing was applied.
			if manifestPath, ok := preprocessedInput.Metadata["vad_manifest_path"]; ok && transcriptResult != nil {
				manifest, mErr := pipeline.ParseVadManifest(manifestPath)
				if mErr != nil {
					logger.Warn("Failed to parse VAD manifest for timestamp remapping", "error", mErr)
				} else {
					transcriptResult = pipeline.RemapTranscriptResult(transcriptResult, manifest)
					logger.Info("Remapped transcription timestamps to original timeline",
						"segments", len(transcriptResult.Segments))
				}
			}
		}

		removeDecoderRepeats(transcriptResult)

		// Perform diarization if requested and not already done by transcription.
		// Diarization is best-effort — failure means no speaker labels but
		// transcription still succeeds (consistent with the parallel path).
		if needsSeparateDiarization {
			logger.Info("Running separate diarization", "model_id", diarizationModelID)
			logPath := filepath.Join(procCtx.OutputDirectory, "transcription.log")
			writeDiaLog := func(msg string) {
				if f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
					fmt.Fprintf(f, "\n[diarization] %s\n", msg)
					f.Close()
				}
			}
			if dResult, dErr := func() (*interfaces.DiarizationResult, error) {
				dAdapter, aErr := u.registry.GetDiarizationAdapter(diarizationModelID)
				if aErr != nil {
					return nil, fmt.Errorf("adapter unavailable: %w", aErr)
				}
				if !dAdapter.IsReady(ctx) {
					logger.Info("Preparing diarization model environment on demand", "model_id", diarizationModelID)
					if pErr := dAdapter.PrepareEnvironment(ctx); pErr != nil {
						return nil, fmt.Errorf("environment setup failed: %w", pErr)
					}
				}
				dParams := u.convertParametersForModel(job.Parameters, diarizationModelID)
				return dAdapter.Diarize(ctx, diarizationInput, dParams, procCtx)
			}(); dErr != nil {
				diarizationResult = dResult
				diarizationErr = dErr
				logger.Warn("Diarization failed, transcription will proceed without speaker labels", "error", dErr)
				writeDiaLog(fmt.Sprintf("ERROR: %v", dErr))
			} else {
				diarizationResult = dResult
			}

			// Merge diarization results with transcription
			if transcriptResult != nil && diarizationResult != nil {
				transcriptResult = u.mergeDiarizationWithTranscription(transcriptResult, diarizationResult)
			}
		}
	}

	// Persist stage outcomes even when diarisation failed but text is usable.
	if transcriptResult != nil {
		annotateOutcomes(transcriptResult, job.Parameters.Diarize, diarizationResult, diarizationErr)
		annotateRunConfiguration(transcriptResult, job.Parameters)
		if job.Parameters.Diarize && diarizationErr == nil {
			refined, refineErr := u.refineNativeWords(ctx, diarizationInput, transcriptResult, procCtx)
			if refineErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				logger.Warn("Supplementary word refinement failed; primary result retained", "job_id", job.ID, "error", refineErr)
				transcriptResult.Metadata["word_refinement_status"] = "failed_primary_retained"
				transcriptResult.Metadata["word_refinement_reason"] = refineErr.Error()
				transcriptResult.Metadata["diarization_status"] = "uncertain"
				transcriptResult.Metadata["diarization_reason"] = "supplementary_word_refinement_failed"
			} else {
				transcriptResult = refined
			}
		}

		if job.Parameters.Task != "translate" && (strings.TrimSpace(transcriptResult.Text) != "" || len(transcriptResult.Segments) > 0 || len(transcriptResult.WordSegments) > 0) {
			check, checkErr := u.checkWording(ctx, processingAudioPath, transcriptResult)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if checkErr != nil {
				logger.Warn("Independent wording check failed", "job_id", job.ID, "error", checkErr)
				check = &interfaces.WordingCheck{Status: "failed"}
			}
			transcriptResult.WordingCheck = check
		}

		if err := u.saveTranscriptionResults(job.ID, transcriptResult, audioInput.Duration.Milliseconds()); err != nil {
			return fmt.Errorf("failed to save transcription results: %w", err)
		}
	}

	return nil
}

// stageReferenceAudio gives app-launched media tools a path inside Plume's data
// directory. On macOS, subprocesses can lose access to a Documents path even
// when the parent process can stat it. APFS clone copies are space-efficient,
// do not share an inode with the preservation source, and remain cancellable
// if macOS blocks while materializing a cloud-backed file.
func (u *UnifiedTranscriptionService) stageReferenceAudio(ctx context.Context, audioPath, jobID string) (string, func(), error) {
	if u.audioStorageMode != AudioStorageReference || strings.TrimSpace(audioPath) == "" {
		return audioPath, func() {}, nil
	}

	stageDir := filepath.Join(u.tempDirectory, "reference-inputs")
	if err := os.MkdirAll(stageDir, 0755); err != nil {
		return "", nil, fmt.Errorf("create reference staging directory: %w", err)
	}

	safeJobID := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(jobID)
	if safeJobID == "" {
		safeJobID = "audio"
	}
	ext := filepath.Ext(audioPath)
	stagePath := filepath.Join(stageDir, safeJobID+ext)
	if err := os.Remove(stagePath); err != nil && !os.IsNotExist(err) {
		return "", nil, fmt.Errorf("remove stale reference staging file: %w", err)
	}

	stagingMethod := "copy"
	if runtime.GOOS == "darwin" {
		if output, err := exec.CommandContext(ctx, "/bin/cp", "-c", "-p", audioPath, stagePath).CombinedOutput(); err == nil {
			stagingMethod = "clone"
		} else if ctx.Err() != nil {
			return "", nil, fmt.Errorf("stage reference audio clone canceled: %w", ctx.Err())
		} else {
			logger.Warn("APFS clone staging failed; falling back to a temporary copy", "error", err, "output", string(output))
			if copyErr := copyFile(audioPath, stagePath); copyErr != nil {
				return "", nil, fmt.Errorf("stage reference audio (clone: %v; copy: %w)", err, copyErr)
			}
		}
	} else if copyErr := copyFile(audioPath, stagePath); copyErr != nil {
		return "", nil, fmt.Errorf("stage reference audio copy: %w", copyErr)
	}

	logger.Info("Staged referenced audio for processing",
		"job_id", jobID,
		"source", audioPath,
		"staged_path", stagePath,
		"method", stagingMethod)

	cleanup := func() {
		if err := os.Remove(stagePath); err != nil && !os.IsNotExist(err) {
			logger.Warn("Failed to clean up staged reference audio", "file", stagePath, "error", err)
		}
	}
	return stagePath, cleanup, nil
}

// processMultiTrackJob handles multi-track audio processing
func (u *UnifiedTranscriptionService) processMultiTrackJob(ctx context.Context, job *models.TranscriptionJob) error {
	logger.Info("Processing multi-track job", "job_id", job.ID, "track_count", len(job.MultiTrackFiles))

	// Create unified processor for this service
	unifiedProcessor := &UnifiedJobProcessor{
		unifiedService: u,
	}

	// Create multi-track transcriber with unified processor and store reference for termination
	transcriber := NewMultiTrackTranscriber(unifiedProcessor)
	u.multiTrackTranscriber = transcriber

	// Process the multi-track transcription
	return transcriber.ProcessMultiTrackTranscription(ctx, job.ID)
}

// TerminateMultiTrackJob terminates a multi-track job and all its individual track jobs
func (u *UnifiedTranscriptionService) TerminateMultiTrackJob(jobID string) error {
	if u.multiTrackTranscriber == nil {
		return fmt.Errorf("no multi-track transcriber available")
	}
	return u.multiTrackTranscriber.TerminateMultiTrackJob(jobID)
}

// IsMultiTrackJob checks if a job is a multi-track job
func (u *UnifiedTranscriptionService) IsMultiTrackJob(jobID string) bool {
	job, err := u.jobRepo.FindByID(context.Background(), jobID)
	if err != nil || job == nil {
		return false
	}
	return job.IsMultiTrack
}

// selectModels determines which models to use based on job parameters
func (u *UnifiedTranscriptionService) selectModels(params models.WhisperXParams) (transcriptionModelID, diarizationModelID string, err error) {
	// Determine transcription model
	switch params.ModelFamily {
	case FamilyNvidiaParakeet:
		transcriptionModelID = ModelParakeet
	case FamilyNvidiaCanary:
		transcriptionModelID = ModelCanary
	case FamilyWhisper:
		transcriptionModelID = ModelWhisperX
	case FamilyOpenAI:
		transcriptionModelID = ModelOpenAI
	case FamilyMistralVoxtral:
		transcriptionModelID = ModelVoxtral
	case FamilyMLXWhisper:
		transcriptionModelID = ModelMLXWhisper
	case FamilyWhisperCpp:
		transcriptionModelID = ModelWhisperCpp
	default:
		transcriptionModelID = ModelWhisperX // Default fallback
	}

	// Determine diarization model if needed
	if params.Diarize {
		switch params.DiarizeModel {
		case DiarizeSortformer:
			diarizationModelID = ModelSortformer
		case DiarizeSherpaOnnx:
			diarizationModelID = ModelSherpaOnnx
		case ModelPyannote, ModelDiarization31, ModelDiarizationCommunity1:
			diarizationModelID = ModelPyannote
		default:
			diarizationModelID = ModelPyannote // Default fallback
		}
	}

	logger.Info("Selected models",
		"transcription", transcriptionModelID,
		"diarization", diarizationModelID,
		"original_family", params.ModelFamily,
		"original_diarize_model", params.DiarizeModel)

	return transcriptionModelID, diarizationModelID, nil
}

// transcriptionIncludesDiarization checks if the transcription model already includes diarization
func (u *UnifiedTranscriptionService) transcriptionIncludesDiarization(modelID string, params models.WhisperXParams) bool {
	// Separate execution preserves model provenance, full audio and stage failures.
	return false
}

// ffprobeOutput represents the JSON output from ffprobe
type ffprobeOutput struct {
	Streams []struct {
		CodecType  string `json:"codec_type"`
		SampleRate string `json:"sample_rate"`
		Channels   int    `json:"channels"`
		Duration   string `json:"duration"`
		CodecName  string `json:"codec_name"`
		BitRate    string `json:"bit_rate"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
		Size     string `json:"size"`
	} `json:"format"`
}

// createAudioInput creates an AudioInput from a file path with real metadata
func (u *UnifiedTranscriptionService) createAudioInput(audioPath string) (interfaces.AudioInput, error) {
	// Get file info
	fileInfo, err := os.Stat(audioPath)
	if err != nil {
		return interfaces.AudioInput{}, fmt.Errorf("failed to stat audio file: %w", err)
	}

	// Determine format from extension
	ext := strings.ToLower(filepath.Ext(audioPath))
	format := strings.TrimPrefix(ext, ".")

	// Use ffprobe to get actual audio metadata
	audioInput := interfaces.AudioInput{
		FilePath: audioPath,
		Format:   format,
		Size:     fileInfo.Size(),
		Metadata: map[string]string{},
	}

	// Run ffprobe to get audio metadata
	cmd := exec.Command(binaries.FFprobe(),
		"-v", "quiet",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		audioPath)

	output, err := cmd.Output()
	if err != nil {
		logger.Warn("Failed to run ffprobe, using defaults", "error", err, "file", audioPath)
		// Fallback to defaults
		audioInput.SampleRate = 16000
		audioInput.Channels = 1
		audioInput.Duration = time.Duration(float64(fileInfo.Size()/32000)) * time.Second
		return audioInput, nil
	}

	// Parse ffprobe output
	var probeData ffprobeOutput
	if err := json.Unmarshal(output, &probeData); err != nil {
		logger.Warn("Failed to parse ffprobe output, using defaults", "error", err)
		audioInput.SampleRate = 16000
		audioInput.Channels = 1
		audioInput.Duration = time.Duration(float64(fileInfo.Size()/32000)) * time.Second
		return audioInput, nil
	}

	// Find the audio stream
	for _, stream := range probeData.Streams {
		if stream.CodecType == "audio" {
			// Parse sample rate
			if sampleRate, err := strconv.Atoi(stream.SampleRate); err == nil {
				audioInput.SampleRate = sampleRate
			} else {
				audioInput.SampleRate = 16000 // Default
			}

			// Set channels
			audioInput.Channels = stream.Channels
			if audioInput.Channels == 0 {
				audioInput.Channels = 1 // Default to mono
			}

			// Parse duration
			if duration, err := strconv.ParseFloat(stream.Duration, 64); err == nil {
				audioInput.Duration = time.Duration(duration * float64(time.Second))
			} else if duration, err := strconv.ParseFloat(probeData.Format.Duration, 64); err == nil {
				audioInput.Duration = time.Duration(duration * float64(time.Second))
			} else {
				// Fallback calculation
				audioInput.Duration = time.Duration(float64(fileInfo.Size()/32000)) * time.Second
			}

			// Store additional metadata
			audioInput.Metadata["codec"] = stream.CodecName
			if stream.BitRate != "" {
				audioInput.Metadata["bitrate"] = stream.BitRate
			}

			break
		}
	}

	// Set defaults if no audio stream found
	if audioInput.SampleRate == 0 {
		audioInput.SampleRate = 16000
	}
	if audioInput.Channels == 0 {
		audioInput.Channels = 1
	}

	logger.Info("Audio metadata extracted",
		"file", audioPath,
		"sample_rate", audioInput.SampleRate,
		"channels", audioInput.Channels,
		"duration", audioInput.Duration,
		"size", audioInput.Size)

	return audioInput, nil
}

// parametersToMap converts WhisperXParams to a generic parameter map
// convertParametersForModel converts WhisperX parameters to model-specific parameters
func (u *UnifiedTranscriptionService) convertParametersForModel(params models.WhisperXParams, modelID string) map[string]interface{} {
	switch modelID {
	case ModelParakeet:
		return u.convertToParakeetParams(params)
	case ModelCanary:
		return u.convertToCanaryParams(params)
	case ModelWhisperX:
		return u.convertToWhisperXParams(params)
	case ModelPyannote:
		return u.convertToPyannoteParams(params)
	case ModelSortformer:
		return u.convertToSortformerParams(params)
	case ModelSherpaOnnx:
		return u.convertToSherpaOnnxParams(params)
	case ModelOpenAI:
		return u.convertToOpenAIParams(params)
	case ModelVoxtral:
		return u.convertToVoxtralParams(params)
	case ModelMLXWhisper:
		return u.convertToMLXWhisperParams(params)
	case ModelWhisperCpp:
		return u.convertToWhisperCppParams(params)
	default:
		// Fallback to legacy conversion
		return u.parametersToMap(params)
	}
}

// convertToOpenAIParams converts to OpenAI-specific parameters
func (u *UnifiedTranscriptionService) convertToOpenAIParams(params models.WhisperXParams) map[string]interface{} {
	paramMap := map[string]interface{}{
		"model":       params.Model,
		"temperature": params.Temperature,
	}

	if params.Language != nil {
		paramMap["language"] = *params.Language
	}
	if params.InitialPrompt != nil {
		paramMap["prompt"] = *params.InitialPrompt
	}

	// Add API key if provided in params (e.g. from UI override)
	if params.APIKey != nil && *params.APIKey != "" {
		paramMap["api_key"] = *params.APIKey
	}

	return paramMap
}

// convertToVoxtralParams converts to Voxtral-specific parameters
func (u *UnifiedTranscriptionService) convertToVoxtralParams(params models.WhisperXParams) map[string]interface{} {
	paramMap := map[string]interface{}{}

	// Language
	if params.Language != nil {
		paramMap["language"] = *params.Language
	} else {
		paramMap["language"] = "en"
	}

	// Max new tokens
	if params.MaxNewTokens != nil {
		paramMap["max_new_tokens"] = *params.MaxNewTokens
	}

	return paramMap
}

// convertToMLXWhisperParams converts to MLX Whisper-specific parameters
func (u *UnifiedTranscriptionService) convertToMLXWhisperParams(params models.WhisperXParams) map[string]interface{} {
	paramMap := map[string]interface{}{
		"model":                       params.Model,
		"task":                        params.Task,
		"beam_size":                   params.BeamSize,
		"temperature":                 params.Temperature,
		"condition_on_previous_text":  params.ConditionOnPreviousText,
		"compression_ratio_threshold": params.CompressionRatioThreshold,
		"logprob_threshold":           params.LogprobThreshold,
		"no_speech_threshold":         params.NoSpeechThreshold,
		"word_timestamps":             true,
	}

	if params.Language != nil {
		paramMap["language"] = *params.Language
	}
	if params.InitialPrompt != nil {
		paramMap["initial_prompt"] = *params.InitialPrompt
	}

	return paramMap
}

// convertToWhisperCppParams converts to whisper.cpp-specific parameters
func (u *UnifiedTranscriptionService) convertToWhisperCppParams(params models.WhisperXParams) map[string]interface{} {
	paramMap := map[string]interface{}{
		"model":     params.Model,
		"task":      params.Task,
		"threads":   params.Threads,
		"beam_size": params.BeamSize,
	}

	if params.Language != nil {
		paramMap["language"] = *params.Language
	}

	return paramMap
}

// convertToParakeetParams converts to Parakeet-specific parameters
func (u *UnifiedTranscriptionService) convertToParakeetParams(params models.WhisperXParams) map[string]interface{} {
	return map[string]interface{}{
		"timestamps":         true,
		"context_left":       params.AttentionContextLeft,
		"context_right":      params.AttentionContextRight,
		"output_format":      OutputFormatJSON,
		"auto_convert_audio": true,
	}
}

// convertToCanaryParams converts to Canary-specific parameters
func (u *UnifiedTranscriptionService) convertToCanaryParams(params models.WhisperXParams) map[string]interface{} {
	paramMap := map[string]interface{}{
		"timestamps":         true,
		"output_format":      OutputFormatJSON,
		"auto_convert_audio": true,
		"task":               params.Task,
	}

	// Set source language
	if params.Language != nil {
		paramMap["source_lang"] = *params.Language
	} else {
		paramMap["source_lang"] = "en"
	}

	// Set target language for translation
	if params.Task == "translate" {
		paramMap["target_lang"] = "en"
	}

	return paramMap
}

// convertToWhisperXParams converts to WhisperX-specific parameters
func (u *UnifiedTranscriptionService) convertToWhisperXParams(params models.WhisperXParams) map[string]interface{} {
	useWhisperXDiarization := false

	// For WhisperX, we use the standard WhisperX parameters (no NVIDIA-specific ones)
	paramMap := map[string]interface{}{
		"model_cache_only":  params.ModelCacheOnly,
		"no_align":          params.NoAlign,
		"suppress_numerals": params.SuppressNumerals,
		"length_penalty":    params.LengthPenalty,
		// Core parameters
		"model":        params.Model,
		"device":       params.Device,
		"device_index": params.DeviceIndex,
		"batch_size":   params.BatchSize,
		"compute_type": params.ComputeType,
		"threads":      params.Threads,

		// Task and language
		"task": params.Task,

		// Diarization
		"diarize": useWhisperXDiarization,

		// Quality settings
		"temperature":                 params.Temperature,
		"best_of":                     params.BestOf,
		"beam_size":                   params.BeamSize,
		"patience":                    params.Patience,
		"condition_on_previous_text":  params.ConditionOnPreviousText,
		"compression_ratio_threshold": params.CompressionRatioThreshold,
		"logprob_threshold":           params.LogprobThreshold,
		"no_speech_threshold":         params.NoSpeechThreshold,

		// VAD settings
		"vad_method":                        params.VadMethod,
		"vad_onset":                         params.VadOnset,
		"vad_offset":                        params.VadOffset,
		"chunk_size":                        params.ChunkSize,
		"whisper_full_audio":                params.WhisperFullAudio || params.VadPreprocess,
		"temperature_increment_on_fallback": params.TemperatureIncrementOnFallback,
	}

	// WhisperX only supports pyannote diarization models. When Sortformer is selected,
	// diarization is run as a separate adapter step, so we intentionally omit diarize_model.
	if useWhisperXDiarization {
		paramMap["diarize_model"] = params.DiarizeModel
	}

	// Handle pointer fields - only add if not nil
	if params.Language != nil {
		paramMap["language"] = *params.Language
	}
	if params.MinSpeakers != nil {
		paramMap["min_speakers"] = *params.MinSpeakers
	}
	if params.MaxSpeakers != nil {
		paramMap["max_speakers"] = *params.MaxSpeakers
	}
	if params.HfToken != nil {
		paramMap["hf_token"] = *params.HfToken
	}
	if params.ModelDir != nil {
		paramMap["model_dir"] = *params.ModelDir
	}
	if params.AlignModel != nil {
		paramMap["align_model"] = *params.AlignModel
	}
	if params.SuppressTokens != nil {
		paramMap["suppress_tokens"] = *params.SuppressTokens
	}
	if params.InitialPrompt != nil {
		paramMap["initial_prompt"] = *params.InitialPrompt
	}

	return paramMap
}

// convertToPyannoteParams converts to PyAnnote-specific parameters
func (u *UnifiedTranscriptionService) convertToPyannoteParams(params models.WhisperXParams) map[string]interface{} {
	paramMap := map[string]interface{}{
		"output_format":      OutputFormatJSON,
		"auto_convert_audio": true,
		"device":             params.DiarizationDevice,
	}

	if params.DiarizationDevice == "" {
		paramMap["device"] = "auto"
	}

	if params.MinSpeakers != nil {
		paramMap["min_speakers"] = *params.MinSpeakers
	}
	if params.MaxSpeakers != nil {
		paramMap["max_speakers"] = *params.MaxSpeakers
	}

	// HF token: prefer explicit job param, fall back to HF_TOKEN env var
	// (seeded from cloud provider store at startup / on save).
	if params.HfToken != nil && strings.TrimSpace(*params.HfToken) != "" {
		paramMap["hf_token"] = *params.HfToken
	} else if token := strings.TrimSpace(os.Getenv("HF_TOKEN")); token != "" {
		paramMap["hf_token"] = token
	}

	return paramMap
}

// convertToSortformerParams converts to Sortformer-specific parameters
func (u *UnifiedTranscriptionService) convertToSortformerParams(params models.WhisperXParams) map[string]interface{} {
	paramMap := map[string]interface{}{
		"output_format":      OutputFormatJSON,
		"auto_convert_audio": true,
	}
	if params.MaxSpeakers != nil {
		paramMap["max_speakers"] = *params.MaxSpeakers
	}
	return paramMap
}

// convertToSherpaOnnxParams converts to sherpa-onnx diarization parameters
func (u *UnifiedTranscriptionService) convertToSherpaOnnxParams(params models.WhisperXParams) map[string]interface{} {
	paramMap := map[string]interface{}{
		"output_format":      OutputFormatJSON,
		"auto_convert_audio": true,
	}
	if params.MinSpeakers != nil {
		paramMap["min_speakers"] = *params.MinSpeakers
	}
	if params.MaxSpeakers != nil {
		paramMap["max_speakers"] = *params.MaxSpeakers
	}
	return paramMap
}

func (u *UnifiedTranscriptionService) parametersToMap(params models.WhisperXParams) map[string]interface{} {
	paramMap := map[string]interface{}{
		// Core parameters
		"model":        params.Model,
		"device":       params.Device,
		"device_index": params.DeviceIndex,
		"batch_size":   params.BatchSize,
		"compute_type": params.ComputeType,
		"threads":      params.Threads,

		// Language and task
		"task": params.Task,

		// Diarization
		"diarize":       params.Diarize,
		"diarize_model": params.DiarizeModel,
	}

	// Handle pointer fields - only add if not nil
	if params.Language != nil {
		paramMap["language"] = *params.Language
	}
	if params.MinSpeakers != nil {
		paramMap["min_speakers"] = *params.MinSpeakers
	}
	if params.MaxSpeakers != nil {
		paramMap["max_speakers"] = *params.MaxSpeakers
	}
	if params.HfToken != nil {
		paramMap["hf_token"] = *params.HfToken
	}
	if params.ModelDir != nil {
		paramMap["model_dir"] = *params.ModelDir
	}
	if params.AlignModel != nil {
		paramMap["align_model"] = *params.AlignModel
	}
	if params.SuppressTokens != nil {
		paramMap["suppress_tokens"] = *params.SuppressTokens
	}
	if params.InitialPrompt != nil {
		paramMap["initial_prompt"] = *params.InitialPrompt
	}

	// Add remaining non-pointer fields
	paramMap["temperature"] = params.Temperature
	paramMap["best_of"] = params.BestOf
	paramMap["beam_size"] = params.BeamSize
	paramMap["patience"] = params.Patience
	paramMap["vad_method"] = params.VadMethod
	paramMap["vad_onset"] = params.VadOnset
	paramMap["vad_offset"] = params.VadOffset
	paramMap["context_left"] = params.AttentionContextLeft
	paramMap["context_right"] = params.AttentionContextRight
	paramMap["timestamps"] = true
	paramMap["output_format"] = OutputFormatJSON
	paramMap["auto_convert_audio"] = true

	// For Canary model, set source and target languages
	if params.ModelFamily == FamilyNvidiaCanary {
		if params.Language != nil {
			paramMap["source_lang"] = *params.Language
		} else {
			paramMap["source_lang"] = "en"
		}

		if params.Task == "translate" {
			paramMap["target_lang"] = "en" // Default target for translation
		} else {
			paramMap["target_lang"] = paramMap["source_lang"]
		}
	}

	return paramMap
}

// mergeDiarizationWithTranscription combines diarization results with transcription
func (u *UnifiedTranscriptionService) mergeDiarizationWithTranscription(transcript *interfaces.TranscriptResult, diarization *interfaces.DiarizationResult) *interfaces.TranscriptResult {
	return u.mergeDiarizationUsingPolicy(transcript, diarization, false)
}

func (u *UnifiedTranscriptionService) mergeDiarizationUsingPolicy(transcript *interfaces.TranscriptResult, diarization *interfaces.DiarizationResult, overlapReview bool) *interfaces.TranscriptResult {
	logger.Info("Merging diarization with transcription",
		"transcript_segments", len(transcript.Segments),
		"diarization_segments", len(diarization.Segments))

	// Create a copy of the transcript to avoid modifying the original
	mergedTranscript := *transcript
	mergedTranscript.Segments = make([]interfaces.TranscriptSegment, len(transcript.Segments))
	copy(mergedTranscript.Segments, transcript.Segments)
	mergedTranscript.Metadata = map[string]string{}
	for k, v := range transcript.Metadata {
		mergedTranscript.Metadata[k] = v
	}
	for k, v := range diarization.Metadata {
		mergedTranscript.Metadata[diarizationMetadataKey(k)] = v
	}
	mergedTranscript.Diarization = diarization
	assignmentTurns := diarization.Segments
	mergedTranscript.Metadata["word_assignment_timeline"] = "primary"
	if overlapReview && len(diarization.RegularSegments) > 0 {
		// An exclusive track picks one voice even when two are audible. Use the
		// overlap-preserving evidence so temporal ties stay explicitly unclear.
		assignmentTurns = diarization.RegularSegments
		mergedTranscript.Metadata["word_assignment_timeline"] = "regular_overlap_aware"
	}

	// Assign speakers to transcript segments based on timing overlap
	for i := range mergedTranscript.Segments {
		segment := &mergedTranscript.Segments[i]
		segment.Speaker = nil
		bestSpeaker := u.findBestSpeakerForSegment(segment.Start, segment.End, assignmentTurns)
		if bestSpeaker != "" {
			segment.Speaker = &bestSpeaker
		}
	}

	// Also assign speakers to words if available
	if len(transcript.WordSegments) > 0 {
		if len(diarization.RegularSegments) > 0 {
			mergedTranscript.Metadata["word_edge_policy"] = "unopposed_both_timelines_v1"
		}
		retainedSpeech := retainedSpeechRegions(transcript.Metadata["vad_retained_speech_regions"])
		assignmentSpeech := retainedSpeechRegions(transcript.Metadata["vad_assignment_speech_regions"])
		if len(assignmentSpeech) == 0 {
			assignmentSpeech = retainedSpeech
		}
		if len(retainedSpeech) > 0 {
			mergedTranscript.Metadata["word_assignment_clock"] = "vad_speech_union_v1"
			mergedTranscript.Metadata["word_timing_review_reason"] = "VAD-spanning word times retained; removed silence excluded from speaker support"
		}
		mergedTranscript.WordSegments = make([]interfaces.TranscriptWord, len(transcript.WordSegments))
		copy(mergedTranscript.WordSegments, transcript.WordSegments)

		for i := range mergedTranscript.WordSegments {
			word := &mergedTranscript.WordSegments[i]
			word.Speaker = nil
			word.SpeakerReview = false
			bestSpeaker := u.findWordSpeakerWithSpeechClock(*word, assignmentTurns, diarization.RegularSegments, assignmentSpeech, retainedSpeech)
			if bestSpeaker != "" {
				word.Speaker = &bestSpeaker
			}
		}

		// A short reply can be acoustically distinct while its aligned word
		// also runs into the restart of the previous speaker.
		restoreIsolatedReplies(mergedTranscript.WordSegments, assignmentTurns, diarization.RegularSegments)

		// Keep the acoustic model's timing decisions. Text-based smoothing
		// cannot establish who actually spoke an ambiguous word.

		// A Whisper segment can span a short exchange between speakers. Keeping
		// only the segment's dominant speaker hides diarization boundaries that
		// were correctly detected at word level, so split mixed segments into
		// speaker-homogeneous runs for display and exported transcripts.
		mergedTranscript.Segments = machineSpeakerPassages(
			mergedTranscript.Segments,
			mergedTranscript.WordSegments,
			diarization,
		)
	}

	return &mergedTranscript
}

const (
	microSpeakerIslandMaxDuration = 0.12
	microSpeakerIslandMaxGap      = 0.25
	delayedBoundaryMaxWords       = 3
	delayedBoundaryMaxDuration    = 1.2
	delayedBoundaryMaxGap         = 0.35
)

type wordSpeakerRun struct {
	speaker string
	start   int
	end     int
}

func smoothWordSpeakerBoundaries(segments []interfaces.TranscriptSegment, words []interfaces.TranscriptWord) {
	if len(words) < 3 {
		return
	}

	removeMicroSpeakerIslands(words)
	snapDelayedSpeakerBoundaries(segments, words)
}

func removeMicroSpeakerIslands(words []interfaces.TranscriptWord) {
	for {
		runs := collectWordSpeakerRuns(words)
		changed := false
		for i := 1; i+1 < len(runs); i++ {
			previous, island, next := runs[i-1], runs[i], runs[i+1]
			if island.speaker == "" || previous.speaker == "" || previous.speaker != next.speaker || island.end-island.start != 1 {
				continue
			}

			word := words[island.start]
			if endsSentence(word.Word) || isLikelyBackchannel(word.Word) || word.End-word.Start > microSpeakerIslandMaxDuration {
				continue
			}
			previousGap := word.Start - words[previous.end-1].End
			nextGap := words[next.start].Start - word.End
			if previousGap > microSpeakerIslandMaxGap || nextGap > microSpeakerIslandMaxGap {
				continue
			}

			setWordSpeaker(&words[island.start], previous.speaker)
			changed = true
			break
		}
		if !changed {
			return
		}
	}
}

func snapDelayedSpeakerBoundaries(segments []interfaces.TranscriptSegment, words []interfaces.TranscriptWord) {
	if len(segments) < 3 {
		return
	}

	type wordRange struct{ start, end int }
	ranges := make([]wordRange, len(segments))
	wordIndex := 0
	for i, segment := range segments {
		for wordIndex < len(words) && wordMidpoint(words[wordIndex]) < segment.Start {
			wordIndex++
		}
		endIndex := wordIndex
		for endIndex < len(words) && wordMidpoint(words[endIndex]) <= segment.End {
			endIndex++
		}
		ranges[i] = wordRange{start: wordIndex, end: endIndex}
		wordIndex = endIndex
	}

	for i := 1; i+1 < len(segments); i++ {
		wordRange := ranges[i]
		if wordRange.end-wordRange.start < 3 {
			continue
		}
		segmentWords := words[wordRange.start:wordRange.end]
		runs := collectWordSpeakerRuns(segmentWords)
		if len(runs) != 2 {
			continue
		}

		leading, destination := runs[0], runs[1]
		previousSpeaker := transcriptSegmentSpeaker(segments[i-1])
		nextSpeaker := transcriptSegmentSpeaker(segments[i+1])
		if previousSpeaker == "" || nextSpeaker == "" || previousSpeaker == nextSpeaker ||
			leading.speaker != previousSpeaker || destination.speaker != nextSpeaker {
			continue
		}
		if leading.end-leading.start > delayedBoundaryMaxWords || destination.end-destination.start < 2 {
			continue
		}
		if leading.end-leading.start == 1 && isLikelyBackchannel(segmentWords[leading.start].Word) {
			continue
		}
		if !startsWithUppercase(segmentWords[leading.start].Word) || !startsWithLowercase(segmentWords[destination.start].Word) ||
			!endsSentence(segmentWords[len(segmentWords)-1].Word) {
			continue
		}

		validLeadingRun := true
		for j := leading.start; j < leading.end; j++ {
			if endsSentence(segmentWords[j].Word) {
				validLeadingRun = false
				break
			}
		}
		if !validLeadingRun {
			continue
		}

		leadingDuration := segmentWords[leading.end-1].End - segmentWords[leading.start].Start
		transitionGap := segmentWords[destination.start].Start - segmentWords[leading.end-1].End
		destinationDuration := segmentWords[destination.end-1].End - segmentWords[destination.start].Start
		if leadingDuration > delayedBoundaryMaxDuration || transitionGap > delayedBoundaryMaxGap || destinationDuration < delayedBoundaryMaxGap {
			continue
		}

		for j := wordRange.start + leading.start; j < wordRange.start+leading.end; j++ {
			setWordSpeaker(&words[j], nextSpeaker)
		}
	}
}

func collectWordSpeakerRuns(words []interfaces.TranscriptWord) []wordSpeakerRun {
	runs := make([]wordSpeakerRun, 0)
	for i := range words {
		speaker := transcriptWordSpeaker(words[i])
		if len(runs) == 0 || runs[len(runs)-1].speaker != speaker {
			runs = append(runs, wordSpeakerRun{speaker: speaker, start: i, end: i + 1})
			continue
		}
		runs[len(runs)-1].end = i + 1
	}
	return runs
}

func transcriptWordSpeaker(word interfaces.TranscriptWord) string {
	if word.Speaker == nil {
		return ""
	}
	return strings.TrimSpace(*word.Speaker)
}

func transcriptSegmentSpeaker(segment interfaces.TranscriptSegment) string {
	if segment.Speaker == nil {
		return ""
	}
	return strings.TrimSpace(*segment.Speaker)
}

func setWordSpeaker(word *interfaces.TranscriptWord, speaker string) {
	value := speaker
	word.Speaker = &value
}

func endsSentence(value string) bool {
	trimmed := strings.TrimSpace(value)
	trimmed = strings.TrimRight(trimmed, "\"'\u2019\u201d)]}")
	return strings.HasSuffix(trimmed, ".") || strings.HasSuffix(trimmed, "!") || strings.HasSuffix(trimmed, "?") || strings.HasSuffix(trimmed, "\u2026")
}

func startsWithUppercase(value string) bool {
	for _, r := range strings.TrimSpace(value) {
		return unicode.IsUpper(r)
	}
	return false
}

func startsWithLowercase(value string) bool {
	for _, r := range strings.TrimSpace(value) {
		return unicode.IsLower(r)
	}
	return false
}

func isLikelyBackchannel(value string) bool {
	normalized := strings.ToLower(strings.Trim(strings.TrimSpace(value), ".,!?;:\"'\u2019\u201d()[]{}"))
	switch normalized {
	case "yeah", "yes", "yep", "yup", "no", "nope", "ok", "okay", "right",
		"mhm", "mm", "mm-hmm", "uh-huh",
		"ja", "nein", "genau", "doch",
		"sim", "não", "sí", "oui", "non":
		return true
	default:
		return false
	}
}

func splitSegmentsAtWordSpeakerChanges(
	segments []interfaces.TranscriptSegment,
	words []interfaces.TranscriptWord,
) []interfaces.TranscriptSegment {
	if len(segments) == 0 || len(words) == 0 {
		return segments
	}

	result := make([]interfaces.TranscriptSegment, 0, len(segments))
	wordIndex := 0
	for _, segment := range segments {
		// Overlapping decoder segments may share a timestamp. Consume matching
		// source words in transcript order before using midpoints as a fallback.
		endIndex := wordIndex
		rest := strings.TrimSpace(segment.Text)
		for rest != "" && endIndex < len(words) {
			w := words[endIndex]
			token := strings.TrimSpace(w.Word)
			if token == "" || w.End < segment.Start-.01 || w.Start > segment.End+.01 || !strings.HasPrefix(rest, token) {
				break
			}
			rest = strings.TrimSpace(rest[len(token):])
			endIndex++
		}
		if rest != "" || endIndex == wordIndex {
			for wordIndex < len(words) && wordMidpoint(words[wordIndex]) < segment.Start {
				wordIndex++
			}
			endIndex = wordIndex
			for endIndex < len(words) && wordMidpoint(words[endIndex]) <= segment.End {
				endIndex++
			}
		}
		segmentWords := words[wordIndex:endIndex]
		wordIndex = endIndex
		if len(segmentWords) == 0 {
			result = append(result, segment)
			continue
		}

		type speakerRun struct {
			speaker string
			words   []interfaces.TranscriptWord
		}
		runs := make([]speakerRun, 0, 2)
		for _, word := range segmentWords {
			speaker := ""
			if word.Speaker != nil && strings.TrimSpace(*word.Speaker) != "" {
				speaker = strings.TrimSpace(*word.Speaker)
			}
			if len(runs) == 0 || runs[len(runs)-1].speaker != speaker {
				runs = append(runs, speakerRun{speaker: speaker})
			}
			runs[len(runs)-1].words = append(runs[len(runs)-1].words, word)
		}

		if len(runs) <= 1 {
			segment.Speaker = nil
			if len(runs) == 1 && runs[0].speaker != "" {
				speaker := runs[0].speaker
				segment.Speaker = &speaker
			}
			result = append(result, segment)
			continue
		}

		// Split the original characters, never regenerate text from aligned words.
		// Alignment can omit punctuation or whole words. If matching fails, keep
		// the original segment unattributed instead of losing or inventing text.
		boundaries := []int{0}
		cursor, matched := 0, true
		for runIndex, run := range runs {
			for wordIndex, word := range run.words {
				token := strings.TrimSpace(word.Word)
				if token == "" {
					continue
				}
				rel := strings.Index(segment.Text[cursor:], token)
				if rel < 0 {
					matched = false
					break
				}
				position := cursor + rel
				if runIndex > 0 && wordIndex == 0 {
					boundaries = append(boundaries, position)
				}
				cursor = position + len(token)
			}
			if !matched {
				break
			}
		}
		if !matched || len(boundaries) != len(runs) {
			segment.Speaker = nil
			result = append(result, segment)
			continue
		}
		boundaries = append(boundaries, len(segment.Text))
		for runIndex, run := range runs {
			if len(run.words) == 0 {
				continue
			}
			// Alignment can move later words backwards in time. Keep spoken
			// order and cover the entire turn, even when its last word ends
			// before its first word starts. Reversed spans break wording checks.
			start, end := run.words[0].Start, run.words[0].End
			for _, word := range run.words[1:] {
				start = min(start, word.Start)
				end = max(end, word.End)
			}
			split := interfaces.TranscriptSegment{
				Start:    start,
				End:      end,
				Text:     segment.Text[boundaries[runIndex]:boundaries[runIndex+1]],
				Language: segment.Language,
			}
			if run.speaker != "" {
				speaker := run.speaker
				split.Speaker = &speaker
			}
			result = append(result, split)
		}
	}

	return result
}

func wordMidpoint(word interfaces.TranscriptWord) float64 {
	return word.Start + (word.End-word.Start)/2
}

func joinTranscriptWords(words []interfaces.TranscriptWord) string {
	var builder strings.Builder
	for _, word := range words {
		text := strings.TrimSpace(word.Word)
		if text == "" {
			continue
		}
		if builder.Len() > 0 && !strings.ContainsRune(".,!?;:%)]}", []rune(text)[0]) {
			builder.WriteByte(' ')
		}
		builder.WriteString(text)
	}
	return builder.String()
}

// findBestSpeakerForSegment finds the speaker with maximum overlap for a given time segment
func (u *UnifiedTranscriptionService) findBestSpeakerForSegment(start, end float64, diarizationSegments []interfaces.DiarizationSegment) string {
	if end < start {
		return ""
	}
	type span struct{ start, end float64 }
	bySpeaker := map[string][]span{}
	for _, turn := range diarizationSegments {
		if end == start {
			if turn.Start <= start && start < turn.End {
				bySpeaker[turn.Speaker] = []span{{0, 1}}
			}
		} else if left, right := max(start, turn.Start), min(end, turn.End); right > left {
			bySpeaker[turn.Speaker] = append(bySpeaker[turn.Speaker], span{left, right})
		}
	}
	best, runner, bestSpeaker := 0.0, 0.0, ""
	for identity, intervals := range bySpeaker {
		sort.Slice(intervals, func(i, j int) bool { return intervals[i].start < intervals[j].start })
		total, left, right := 0.0, intervals[0].start, intervals[0].end
		for _, interval := range intervals[1:] {
			if interval.start <= right {
				right = max(right, interval.end)
			} else {
				total += right - left
				left, right = interval.start, interval.end
			}
		}
		total += right - left
		if total > best {
			runner = best
			best = total
			bestSpeaker = identity
		} else if total > runner {
			runner = total
		}
	}
	duration := end - start
	if duration == 0 {
		duration = 1
	}
	if best < duration*0.5 || best-runner < duration*0.1 {
		return ""
	}
	return bestSpeaker
}

// saveTranscriptionResults saves the transcription results to the database
func (u *UnifiedTranscriptionService) saveTranscriptionResults(jobID string, result *interfaces.TranscriptResult, audioDurationMillis int64) error {
	// Retain every model result for forensic review, including a rejected one.
	// This artifact is private and never replaces the accepted bundle files.
	if raw, err := json.Marshal(result); err == nil {
		directory := filepath.Join(u.outputDirectory, jobID, "candidates")
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return err
		}
		path := filepath.Join(directory, fmt.Sprintf("%d.json", time.Now().UnixNano()))
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			return err
		}
	}
	if err := validateTranscriptQuality(result); err != nil {
		logger.Error("Transcript failed quality gate", "job_id", jobID, "error", err)
		return err
	}

	// Convert result to JSON string for database storage
	resultJSON, err := u.convertTranscriptResultToJSON(result)
	if err != nil {
		return fmt.Errorf("failed to convert result to JSON: %w", err)
	}

	// Update the job in the database
	if err := u.jobRepo.UpdateTranscript(context.Background(), jobID, resultJSON, audioDurationMillis); err != nil {
		return fmt.Errorf("failed to update job transcript: %w", err)
	}

	job, err := u.jobRepo.FindByID(context.Background(), jobID)
	if err != nil {
		return err
	}
	if job.CandidateTranscriptRevisionID != nil {
		logger.Info("Rerun saved for review; accepted transcript retained", "job_id", jobID)
		return nil
	}
	if err := u.materializeTranscriptArtifacts(context.Background(), jobID, resultJSON); err != nil {
		logger.Warn("Failed to materialize transcript artifacts", "job_id", jobID, "error", err)
	}

	logger.Info("Saved transcription results", "job_id", jobID, "text_length", len(result.Text))
	return nil
}

// convertTranscriptResultToJSON converts the interface result to JSON format
func (u *UnifiedTranscriptionService) convertTranscriptResultToJSON(result *interfaces.TranscriptResult) (string, error) {
	// Now that the struct fields match the JSON field names, we can directly marshal
	jsonBytes, err := json.Marshal(result)
	if err != nil {
		return "", err
	}

	return string(jsonBytes), nil
}

// GetSupportedModels returns all supported models through the new architecture
func (u *UnifiedTranscriptionService) GetSupportedModels() map[string]interfaces.ModelCapabilities {
	return u.registry.GetAllCapabilities()
}

// GetModelStatus returns the status of all models
func (u *UnifiedTranscriptionService) GetModelStatus(ctx context.Context) map[string]bool {
	return u.registry.GetModelStatus(ctx)
}

// ValidateModelParameters validates parameters for a specific model
func (u *UnifiedTranscriptionService) ValidateModelParameters(modelID string, params map[string]interface{}) error {
	return u.registry.ValidateModelParameters(modelID, params)
}

// Helper functions
func max(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func min(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

type markdownTranscriptSegment struct {
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Text    string  `json:"text"`
	Speaker *string `json:"speaker,omitempty"`
}

type markdownTranscriptPayload struct {
	Text     string                      `json:"text"`
	Segments []markdownTranscriptSegment `json:"segments,omitempty"`
	Metadata map[string]string           `json:"metadata"`
}

func shortID(value string) string {
	if len(value) <= 8 {
		return value
	}
	return value[:8]
}

func formatMMSS(seconds float64) string {
	if seconds < 0 {
		seconds = 0
	}
	total := int(seconds)
	minutes := total / 60
	secs := total % 60
	return fmt.Sprintf("%d:%02d", minutes, secs)
}

func renderMarkdownTranscript(job *models.TranscriptionJob, payload *markdownTranscriptPayload, speakerNames map[string]string) string {
	title := "Untitled"
	if job.Title != nil && strings.TrimSpace(*job.Title) != "" {
		title = strings.TrimSpace(*job.Title)
	}
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString(fmt.Sprintf("id: %s\n", job.ID))
	b.WriteString(fmt.Sprintf("title: %q\n", title))
	b.WriteString(fmt.Sprintf("status: %s\n", job.Status))
	b.WriteString(fmt.Sprintf("created_at: %s\n", job.CreatedAt.Format(time.RFC3339)))
	b.WriteString(fmt.Sprintf("updated_at: %s\n", job.UpdatedAt.Format(time.RFC3339)))
	b.WriteString("format: transcript-markdown-v1\n")
	b.WriteString("---\n\n")
	b.WriteString(fmt.Sprintf("# %s\n\n", title))
	if status := payload.Metadata["diarization_status"]; status == "uncertain" || status == "failed" {
		b.WriteString("> Text ready · speakers need review. Unattributed turns are marked Speaker unclear.\n\n")
	}

	if len(payload.Segments) == 0 {
		b.WriteString(strings.TrimSpace(payload.Text))
		b.WriteString("\n")
		return b.String()
	}

	// Compact view: group consecutive same-speaker segments, no timestamps.
	var currentSpeaker string
	var groupTexts []string

	flushGroup := func() {
		if len(groupTexts) == 0 {
			return
		}
		if currentSpeaker != "" {
			b.WriteString("**" + currentSpeaker + "**\n\n")
		}
		b.WriteString(strings.Join(groupTexts, " "))
		b.WriteString("\n\n")
		groupTexts = nil
	}

	for _, segment := range payload.Segments {
		speaker := ""
		if payload.Metadata["diarization_status"] != "" && payload.Metadata["diarization_status"] != "not_requested" {
			speaker = "Speaker unclear"
		}
		if segment.Speaker != nil && strings.TrimSpace(*segment.Speaker) != "" {
			speaker = strings.TrimSpace(*segment.Speaker)
			if name, ok := speakerNames[speaker]; ok && name != "" {
				speaker = name
			} else {
				speaker = FormatSpeakerLabel(speaker)
			}
		}

		if speaker != currentSpeaker {
			flushGroup()
			currentSpeaker = speaker
		}
		if text := strings.TrimSpace(segment.Text); text != "" {
			groupTexts = append(groupTexts, text)
		}
	}
	flushGroup()

	return b.String()
}

func (u *UnifiedTranscriptionService) materializeTranscriptArtifacts(ctx context.Context, jobID string, transcriptJSON string) error {
	job, err := u.jobRepo.FindByID(ctx, jobID)
	if err != nil {
		return err
	}

	var activeVault models.Vault
	vaultErr := database.DB.WithContext(ctx).Where("is_active = ?", true).First(&activeVault).Error

	// Re-transcription: reuse the existing bundle directory if it exists on disk.
	// This prevents creating duplicate " 2" directories via BundleTargetDir.
	var targetDir string
	if job.ArtifactDir != nil && *job.ArtifactDir != "" {
		if _, statErr := os.Stat(*job.ArtifactDir); statErr == nil {
			targetDir = *job.ArtifactDir
			logger.Info("materialize: re-transcription — reusing existing bundle dir",
				"job_id", jobID, "dir", targetDir)
			if vaultErr == nil {
				job.VaultID = &activeVault.ID
			}
		}
	}

	// First transcription (or existing dir was deleted): compute a new bundle dir.
	if targetDir == "" {
		if vaultErr == nil {
			title := "transcript"
			if job.Title != nil && strings.TrimSpace(*job.Title) != "" {
				title = *job.Title
			}
			targetDir = BundleTargetDir(activeVault.Path, title, job.ID)
			job.VaultID = &activeVault.ID
		} else {
			targetDir = filepath.Join(u.outputDirectory, job.ID)
		}
		logger.Debug("materialize: new bundle dir",
			"job_id", jobID, "target_dir", targetDir)
	}

	if err := os.MkdirAll(targetDir, 0755); err != nil {
		return err
	}

	jsonPath := filepath.Join(targetDir, "transcript.json")
	mdPath := filepath.Join(targetDir, "transcript.md")

	var pretty interface{}
	if err := json.Unmarshal([]byte(transcriptJSON), &pretty); err == nil {
		if payload, marshalErr := json.MarshalIndent(pretty, "", "  "); marshalErr == nil {
			if err := os.WriteFile(jsonPath, payload, 0644); err != nil {
				return err
			}
		}
	} else {
		if err := os.WriteFile(jsonPath, []byte(transcriptJSON), 0644); err != nil {
			return err
		}
	}

	var markdownPayload markdownTranscriptPayload
	if err := json.Unmarshal([]byte(transcriptJSON), &markdownPayload); err != nil {
		return err
	}

	// Load speaker mappings so markdown uses custom names instead of SPEAKER_00
	speakerNames := make(map[string]string)
	smRepo := repository.NewSpeakerMappingRepository(database.DB)
	if mappings, smErr := smRepo.ListByJob(ctx, jobID); smErr == nil {
		for _, m := range mappings {
			if m.CustomName != "" && m.CustomName != m.OriginalSpeaker {
				speakerNames[m.OriginalSpeaker] = m.CustomName
			}
		}
	}

	markdown := renderMarkdownTranscript(job, &markdownPayload, speakerNames)
	if err := os.WriteFile(mdPath, []byte(markdown), 0644); err != nil {
		return err
	}

	// Materialize audio according to the configured storage policy.
	if job.AudioPath != "" {
		newAudioPath, moveErr := MaterializeAudioToBundle(job.AudioPath, targetDir, u.audioStorageMode)
		if moveErr != nil {
			return fmt.Errorf("failed to materialize audio using %q mode: %w", u.audioStorageMode, moveErr)
		}
		job.AudioPath = newAudioPath
	}

	job.ArtifactDir = &targetDir
	job.TranscriptJSONPath = &jsonPath
	job.TranscriptMarkdownPath = &mdPath

	// Write initial metadata.json sidecar (no summaries/notes at creation time)
	meta := BuildMetadataFromJob(job, nil, nil, nil)
	if metaErr := WriteMetadata(targetDir, meta); metaErr != nil {
		logger.Warn("materialize: failed to write initial metadata.json",
			"job_id", jobID, "dir", targetDir, "error", metaErr)
	} else if u.markSelfWriteHook != nil {
		// Mark the metadata.json as self-written so the BundleWatcher doesn't
		// re-import it — updateFromMetadata destructively replaces summaries/notes,
		// and at this point the metadata has nil for both.
		u.markSelfWriteHook(MetadataPath(targetDir))
	}

	if err := u.jobRepo.Update(ctx, job); err != nil {
		return err
	}

	// Invoke post-materialization hook (e.g. auto-publish to Obsidian)
	if u.postMaterializeHook != nil {
		u.postMaterializeHook(job)
	}

	return nil
}
