// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/confighub/installer/pkg/installer"
)

func newInstallCmd() *cobra.Command {
	var (
		answers     flowOptions
		flags       uploadFlags
		yes         bool
		kubeContext string
		httpCheck   httpCheckOptions
	)
	cmd := &cobra.Command{
		Use:   "install <package>",
		Short: "Install a package into ConfigHub: pull, wizard, render and upload",
		Long: `Install takes a package to its Spaces in ConfigHub in one command: setup
--pull <package> followed by upload.

` + packageRefHelp + `

Install checks the ConfigHub session before pulling anything. It does not
release the Spaces, and creates no variants or Targets.

Installing again upgrades: a work-dir with an earlier install, or a Space
whose installer record holds one, is re-entered as setup re-enters it, so
answers still apply carry forward, and only what changed is written.

--space, which is required, is the Space to install into: the installer
record there is re-entered, and the package uploads to it. Its
dependencies, if it has any, upload into the Spaces --space-pattern names.

The upload asks before emptying Units whose resources are no longer
rendered, as upload does, unless --yes is given. Rendered Secrets stay in
<work-dir>/out/secrets/ and are never uploaded.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := commandContext(cmd)
			imagePatch := metricsPatchRequested(args[0], answers.setImage)
			if cmd.Flags().Changed("kube-context") || imagePatch || httpCheck.requested(cmd) {
				return installImagePatch(cmd, flags.space, kubeContext, answers.namespace, args[0], answers.setImage, httpCheck)
			}
			flags.noteChanged(cmd)
			answers.pullRef = args[0]
			answers.workDir = flags.workDir
			answers.runRender = true
			setup, err := answers.setupOptions()
			if err != nil {
				return err
			}
			uploadOpts, err := flags.options()
			if err != nil {
				return err
			}
			opts := installer.InstallOptions{Space: flags.space, Setup: setup, Upload: uploadOpts}
			if !yes {
				opts.ConfirmEmpty = confirmEmpties
			}

			inst, err := newInstaller(ctx, true)
			if err != nil {
				return err
			}
			res, err := inst.Install(ctx, opts)
			if err != nil && res.Upload == nil {
				return installError(inst, res, err, setup.WorkDir)
			}
			return reportUpload(ctx, res.Upload, err, "installing")
		},
	}
	httpCheck.register(cmd)
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "cluster context to inspect for an in-place image update")
	registerAnswerFlags(cmd, &answers)
	flags.register(cmd)
	cmd.Flags().Lookup("space").Usage = "Space to install into (required): its installer record is re-entered, and the package uploads to it; dependencies upload into --space-pattern's Spaces"
	_ = cmd.MarkFlagRequired("space")
	cmd.Flags().BoolVar(&yes, "yes", false, "empty Units whose resources left the render without asking")
	return cmd
}

const metricsPatchPackage = metricsPackage + ":3.13.0"

// Match a request to change just the installed executable. Keep ordinary
// package installs on their existing path.
func metricsPatchRequested(ref string, images []string) bool {
	if ref != metricsPatchPackage || len(images) != 1 {
		return false
	}
	name, value, ok := strings.Cut(images[0], "=")
	return ok && name == metricsImage && (value == metricsPatch || value == metricsImage+":v0.8.1")
}

func installImagePatch(cmd *cobra.Command, space, kubeContext, namespace, ref string, images []string, httpCheck httpCheckOptions) error {
	if strings.TrimSpace(kubeContext) == "" || strings.TrimSpace(space) == "" {
		return fmt.Errorf("select the existing installation with --space and --kube-context")
	}
	var extra []string
	cmd.Flags().Visit(func(f *pflag.Flag) {
		switch f.Name {
		case "space", "kube-context", "set-image", "namespace", "non-interactive", "http-service", "http-path", "http-port", "expect-body-sha256":
		default:
			extra = append(extra, "--"+f.Name)
		}
	})
	if len(extra) > 0 {
		return fmt.Errorf("image-only update cannot also apply %s", strings.Join(extra, ", "))
	}
	ctx := commandContext(cmd)
	inst, err := newInstaller(ctx, false)
	if err != nil {
		return err
	}
	result, plan, err := assessImageRequest(ctx, inst, space, kubeContext, namespace, ref, images, httpCheck)
	if err != nil {
		return err
	}
	if err := writeAssessment(cmd.OutOrStdout(), result); err != nil {
		return err
	}
	if result.Decision == "up-to-date" {
		return nil
	}
	if plan == nil {
		return fmt.Errorf("image update has not completed: %s", result.Decision)
	}
	if err := inst.ApplyDeploymentImagePatch(ctx, plan); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Updated Unit %s/%s to %s without running setup. Publish and deliver its release to roll out the image.\n", plan.Space, plan.Unit, plan.DesiredImage)
	return err
}

// installError adds the flag or command that remedies an install that stopped
// before uploading, when there is one.
func installError(inst *cliInstaller, res *installer.InstallResult, err error, workDir string) error {
	switch {
	case errors.Is(err, installer.ErrNoConfigHub) && inst.hubErr != nil:
		return notAuthenticated(inst.hubErr)
	case errors.Is(err, installer.ErrNotAuthenticated):
		return notAuthenticated(err)
	case res.Setup == nil:
		return setupError(err, workDir)
	}
	return uploadError(err, workDir)
}
