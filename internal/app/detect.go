package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"

	"github.com/spf13/cobra"
	"penta/internal/autodetect"
	"penta/internal/scope"
	"penta/internal/security"
	"penta/internal/target"
	"penta/internal/wizard"
)

const maxScopeFileSize = scope.MaxScopeDocumentSize

type detectOutput struct {
	autodetect.DetectionResult
	Questionnaire wizard.Answers `json:"questionnaire"`
}

func newDetectCommand() *cobra.Command {
	var targets []string
	var targetFile, scopeFile, answersFile string
	var ackAuthorized, nonInteractive, jsonOutput bool
	command := &cobra.Command{
		Use:   "detect",
		Short: "Identify infrastructure metadata within the authorized scope",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(targets) == 0 && targetFile == "" {
				return errors.New("detect requires --target or --target-file")
			}
			if scopeFile == "" {
				return errors.New("detect requires --scope with an explicit authorization scope")
			}
			if !ackAuthorized {
				return errors.New("detect requires --ack-authorized to confirm authorization for the listed targets")
			}
			targetInput, err := collectTargetInput(targets, targetFile)
			if err != nil {
				return err
			}
			normalizedTargets, err := target.Parse(targetInput)
			if err != nil {
				return fmt.Errorf("parse targets: %w", err)
			}
			auditScope, err := readScope(scopeFile)
			if err != nil {
				return err
			}
			store := wizard.DefaultStore()
			if answersFile != "" {
				store = wizard.Store{Path: answersFile}
			}
			savedAnswers, err := store.Load()
			if err != nil {
				return fmt.Errorf("load saved questionnaire answers: %w", err)
			}
			engine := autodetect.NewEngine()
			result, err := engine.Detect(cmd.Context(), normalizedTargets, auditScope)
			if err != nil {
				return fmt.Errorf("auto-detect: %w", err)
			}
			questionnaire, err := wizard.New(nil, savedAnswers, nonInteractive)
			if err != nil {
				return fmt.Errorf("prepare questionnaire: %w", err)
			}
			if !nonInteractive {
				promptOutput := cmd.OutOrStdout()
				if jsonOutput {
					promptOutput = cmd.ErrOrStderr()
				}
				if err := runQuestionnaire(cmd.InOrStdin(), promptOutput, &questionnaire); err != nil {
					return err
				}
			}
			persistentAnswers := questionnaire.PersistentAnswers()
			if len(persistentAnswers) > 0 {
				if err := store.Save(persistentAnswers); err != nil {
					return fmt.Errorf("save questionnaire answers: %w", err)
				}
			}
			output := detectOutput{DetectionResult: result, Questionnaire: questionnaire.Answers()}
			if jsonOutput {
				encoder := json.NewEncoder(cmd.OutOrStdout())
				encoder.SetIndent("", "  ")
				return encoder.Encode(output)
			}
			return writeDetectionText(cmd.OutOrStdout(), output)
		},
	}
	command.Flags().StringArrayVarP(&targets, "target", "t", nil, "Audit target; repeat the flag or provide a comma-separated list")
	command.Flags().StringVar(&targetFile, "target-file", "", "Text file with one target per line")
	command.Flags().StringVarP(&scopeFile, "scope", "s", "", "Path to the YAML authorization scope file")
	command.Flags().BoolVar(&ackAuthorized, "ack-authorized", false, "Confirm authorization for every listed target")
	command.Flags().BoolVar(&nonInteractive, "non-interactive", false, "Do not prompt; unanswered fields remain unknown")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Print structured JSON with evidence and unknown fields")
	command.Flags().StringVar(&answersFile, "answers-file", "", "Path to saved local answers; defaults to the workspace")
	return command
}

func collectTargetInput(targets []string, targetFile string) (string, error) {
	inputs := append([]string(nil), targets...)
	if targetFile != "" {
		data, err := readBoundedFile(targetFile, maxScopeFileSize)
		if err != nil {
			return "", fmt.Errorf("read target file: %w", err)
		}
		inputs = append(inputs, string(data))
	}
	return strings.Join(inputs, "\n"), nil
}

func readScope(path string) (scope.Scope, error) {
	data, err := readBoundedFile(path, maxScopeFileSize)
	if err != nil {
		return scope.Scope{}, fmt.Errorf("read scope: %w", err)
	}
	parsed, err := scope.Parse(bytes.NewReader(data))
	if err != nil {
		return scope.Scope{}, fmt.Errorf("parse scope: %w", err)
	}
	return parsed, nil
}

// detectWithScope is shared by CLI and TUI. The caller must obtain explicit
// authorization acknowledgment before invoking it.
func detectWithScope(ctx context.Context, targetInput, scopePath string) (autodetect.DetectionResult, error) {
	if strings.TrimSpace(targetInput) == "" {
		return autodetect.DetectionResult{}, errors.New("at least one target is required")
	}
	if strings.TrimSpace(scopePath) == "" {
		return autodetect.DetectionResult{}, errors.New("an explicit scope file is required")
	}
	targets, err := target.Parse(targetInput)
	if err != nil {
		return autodetect.DetectionResult{}, fmt.Errorf("parse targets: %w", err)
	}
	auditScope, err := readScope(scopePath)
	if err != nil {
		return autodetect.DetectionResult{}, err
	}
	result, err := autodetect.NewEngine().Detect(ctx, targets, auditScope)
	if err != nil {
		return autodetect.DetectionResult{}, fmt.Errorf("auto-detect: %w", err)
	}
	return result, nil
}

func runQuestionnaire(input io.Reader, output io.Writer, questionnaire *wizard.Questionnaire) error {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 1024), 4096)
	for {
		question, ok := questionnaire.CurrentQuestion()
		if !ok {
			return nil
		}
		position, total := questionnaire.Position()
		if _, err := io.WriteString(output, wizard.RenderQuestion(question, position, total)); err != nil {
			return err
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return fmt.Errorf("read questionnaire answer: %w", err)
			}
			return errors.New("questionnaire input ended; pass --non-interactive to use defaults")
		}
		_, err := questionnaire.Apply(scanner.Text())
		if errors.Is(err, wizard.ErrNoPreviousQuestion) {
			if _, writeErr := fmt.Fprintln(output, "Already at the first question."); writeErr != nil {
				return writeErr
			}
			continue
		}
		if err != nil {
			if _, writeErr := fmt.Fprintf(output, "%s\n", security.EscapeTerminalControls(security.Redact(err.Error()))); writeErr != nil {
				return writeErr
			}
		}
	}
}

func writeDetectionText(writer io.Writer, output detectOutput) error {
	display := func(value string) string {
		return security.EscapeTerminalControls(security.Redact(value))
	}
	if _, err := fmt.Fprintln(writer, "PENTAGRA AUTO-DETECT"); err != nil {
		return err
	}
	for _, item := range output.Targets {
		if _, err := fmt.Fprintf(writer, "\nTarget: %s (%s)\n", display(displayTarget(item.Target)), display(item.Status)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(writer, "\nFingerprints:"); err != nil {
		return err
	}
	for _, fingerprint := range output.Fingerprints {
		class := string(fingerprint.ConfidenceClass)
		if class == "" {
			class = "unknown"
		}
		if _, err := fmt.Fprintf(writer, "  [%s] %-32s %s\n", display(class), display(fingerprint.Name), display(fingerprint.Target)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(writer, "\nEvidence:"); err != nil {
		return err
	}
	for _, evidence := range output.Evidence {
		if _, err := fmt.Fprintf(writer, "  %s %s: %s\n", display(evidence.ID), display(evidence.Target), display(evidence.Summary)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(writer, "\nUnknown:"); err != nil {
		return err
	}
	for _, unknown := range output.Unknown {
		if _, err := fmt.Fprintf(writer, "  [UNKNOWN] %s\n", display(unknown)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(writer, "\nProfile recommendations:"); err != nil {
		return err
	}
	for _, recommendation := range output.Recommendations {
		class := string(recommendation.ConfidenceClass)
		if class == "" {
			class = "unknown"
		}
		if _, err := fmt.Fprintf(writer, "  [%s] %-24s %-10s %s\n", display(class), display(recommendation.ProfileID), display(recommendation.Status), display(recommendation.Name)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(writer, "\nLimitations:"); err != nil {
		return err
	}
	for _, limitation := range output.Limitations {
		if _, err := fmt.Fprintf(writer, "  - %s\n", display(limitation)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(writer, "\nQuestionnaire:"); err != nil {
		return err
	}
	for _, field := range []string{"operating_system", "vpn", "access", "configuration_access"} {
		answer, ok := output.Questionnaire[field]
		if !ok {
			continue
		}
		value := strings.Join(answer.Values, ", ")
		if answer.Skipped {
			value = "skipped"
		}
		if _, err := fmt.Fprintf(writer, "  %s: %s\n", display(field), display(value)); err != nil {
			return err
		}
	}
	return nil
}

func displayTarget(endpoint target.Target) string {
	host := endpoint.Host
	if address, err := netip.ParseAddr(host); err == nil && address.Is6() {
		host = "[" + host + "]"
	}
	if endpoint.Port != 0 {
		address := net.JoinHostPort(strings.Trim(host, "[]"), fmt.Sprint(endpoint.Port))
		if endpoint.Scheme != "" {
			return endpoint.Scheme + "://" + address
		}
		return address
	}
	if endpoint.Scheme != "" {
		return endpoint.Scheme + "://" + host
	}
	return host
}
