package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/divergedev/diverge/pkg/doctor"
)

func newDoctorCmd(app *App) *cobra.Command {
	var (
		outputJSON      bool
		lockdownProfile string
		postureFile     string
	)

	cmd := &cobra.Command{
		Use:   "doctor [environment]",
		Short: "Inspect cluster workloads and diagnose environment failures",
		Long: `Runs automated root-cause diagnostics across Kubernetes workloads, init containers,
pod scheduling, and database migrations. Detects CrashLoopBackOff, OOMKilled, image pull
failures, and missing configurations with actionable remediation advice.`,
		Example: `	# Diagnose current namespace
	diverge doctor

	# Diagnose a specific preview environment
	diverge doctor pr-42 -n default

	# Machine-readable output for AI agents & CI
	diverge doctor pr-42 --json

	# Offline lockdown profile posture check
	diverge doctor --lockdown-profile sovereign_cell --posture-file posture.yaml --json`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeEnvironmentNames(app),
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if lockdownProfile != "" {
				return nil
			}
			return app.ResolveNamespace()
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if lockdownProfile != "" {
				var posture doctor.ClusterPosture
				if postureFile != "" {
					loaded, err := doctor.LoadClusterPostureFile(postureFile)
					if err != nil {
						return err
					}
					posture = loaded
				}
				report, err := doctor.EvaluateLockdownProfile(lockdownProfile, posture)
				if err != nil {
					return err
				}
				if outputJSON {
					if err := doctor.FormatLockdownJSON(cmd.OutOrStdout(), report); err != nil {
						return err
					}
				} else {
					if err := doctor.FormatLockdownTable(cmd.OutOrStdout(), report); err != nil {
						return err
					}
				}
				if !report.Passed {
					return fmt.Errorf("lockdown profile %q failed posture checks", report.Profile)
				}
				return nil
			}

			var envName string
			if len(args) > 0 {
				envName = args[0]
			}

			client, _, err := app.KubeClient()
			if err != nil {
				return fmt.Errorf("failed to connect to cluster: %w", err)
			}

			diagnoser := doctor.NewDiagnoser(client)
			report, err := diagnoser.Diagnose(cmd.Context(), app.Namespace, envName)
			if err != nil {
				return fmt.Errorf("diagnostic check failed: %w", err)
			}

			if outputJSON {
				if err := doctor.FormatJSON(cmd.OutOrStdout(), report); err != nil {
					return err
				}
			} else {
				if err := doctor.FormatTable(cmd.OutOrStdout(), report); err != nil {
					return err
				}
			}

			if !report.Healthy {
				return fmt.Errorf("doctor detected %d issue(s) requiring attention", len(report.Issues))
			}

			return nil
		},
	}

	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output results in JSON format")
	cmd.Flags().StringVar(&lockdownProfile, "lockdown-profile", "", "Evaluate cluster posture against a lockdown profile (standard|regulated|sovereign_cell)")
	cmd.Flags().StringVar(&postureFile, "posture-file", "", "Path to JSON/YAML ClusterPosture snapshot for --lockdown-profile")
	return cmd
}
