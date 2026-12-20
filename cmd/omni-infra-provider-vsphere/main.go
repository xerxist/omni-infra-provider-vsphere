// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package main is the root cmd of the provider script.
package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/siderolabs/image-factory/pkg/schematic"
	"github.com/siderolabs/omni/client/pkg/client"
	"github.com/siderolabs/omni/client/pkg/client/omni"
	"github.com/siderolabs/omni/client/pkg/imagefactory"
	"github.com/siderolabs/omni/client/pkg/infra"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/spf13/cobra"
	"github.com/vmware/govmomi/session/keepalive"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/buildinfo"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/formschema"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/inventory"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider"
	"github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/provider/meta"
)

//go:embed data/schema.json
var schema string

//go:embed data/icon.svg
var icon []byte

// soapKeepAliveHandler creates a handler function that actively tests the vSphere connection.
func soapKeepAliveHandler(ctx context.Context, c *vim25.Client, logger *zap.Logger) func() error {
	return func() error {
		logger.Debug("executing SOAP keep-alive handler")

		t, err := methods.GetCurrentTime(ctx, c)
		if err != nil {
			logger.Error("SOAP keep-alive failed", zap.Error(err))

			return err
		}

		logger.Debug("SOAP keep-alive successful", zap.Time("vcenter_time", *t))

		return nil
	}
}

// rootCmd represents the base command when called without any subcommands.
var rootCmd = &cobra.Command{
	Use:          "provider",
	Short:        "vSphere Omni infrastructure provider",
	Long:         `Connects to Omni as an infra provider and manages VMs in vSphere`,
	Version:      buildinfo.Version,
	SilenceUsage: true,
	// The provider takes flags only. Stated explicitly, as Cobra's default for a
	// root command with subcommands reports any argument as an unknown command.
	Args: cobra.NoArgs,
	// A shell completion script is of no use in the distroless image.
	CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	RunE: func(cmd *cobra.Command, _ []string) error {
		loggerConfig := zap.NewProductionConfig()

		logger, err := loggerConfig.Build(
			zap.AddStacktrace(zapcore.ErrorLevel),
		)
		if err != nil {
			return fmt.Errorf("failed to create logger: %w", err)
		}

		if cfg.omniAPIEndpoint == "" {
			return fmt.Errorf("omni-api-endpoint flag is not set")
		}

		if cfg.provisionConcurrency == 0 {
			return fmt.Errorf("provision-concurrency must be at least 1")
		}

		serviceAccountKey, err := resolveServiceAccountKey(cfg.serviceAccountKey, cfg.serviceAccountKeyFile)
		if err != nil {
			return err
		}

		vsphereConfig, err := loadConfig(cfg.configFile)
		if err != nil {
			return err
		}

		vsphereClient, userInfo, err := connectVSphere(cmd.Context(), vsphereConfig)
		if err != nil {
			return err
		}

		defer func() {
			if logoutErr := vsphereClient.Logout(context.WithoutCancel(cmd.Context())); logoutErr != nil {
				logger.Error("failed to logout from vSphere", zap.Error(logoutErr))
			}
		}()

		// Enable session keep-alive with active SOAP handler (ping every 1 minute)
		vsphereClient.RoundTripper = keepalive.NewHandlerSOAP(
			vsphereClient.RoundTripper,
			1*time.Minute,
			soapKeepAliveHandler(context.Background(), vsphereClient.Client, logger),
		)

		provisioner := provider.NewProvisioner(vsphereClient, logger, userInfo)

		if vsphereConfig.VSphere.ImageImport != nil {
			provisioner.SetImageLibrary(vsphereConfig.VSphere.ImageImport.ContentLibrary)
		}

		clientOptions := []client.Option{
			client.WithInsecureSkipTLSVerify(cfg.insecureSkipVerify),
			// infra.Provider.Run adds this itself only when it creates the client.
			client.WithOmniClientOptions(omni.WithProviderID(meta.ProviderID)),
		}

		if serviceAccountKey != "" {
			clientOptions = append(clientOptions, client.WithServiceAccount(serviceAccountKey))
		}

		// The client is created here rather than by infra.Provider.Run, so the
		// machine class form can be refreshed over the same connection.
		omniClient, err := client.New(cfg.omniAPIEndpoint, clientOptions...)
		if err != nil {
			return fmt.Errorf("failed to create Omni client: %w", err)
		}

		defer omniClient.Close() //nolint:errcheck

		omniState := omniClient.Omni().State()

		providerSchema := schema

		if cfg.formDropdowns {
			refresher := &formschema.Refresher{
				Base: schema,
				Collect: func(ctx context.Context) (*inventory.Snapshot, error) {
					return inventory.Collect(ctx, vsphereClient.Client, inventory.Options{Userinfo: userInfo})
				},
				Publish: func(ctx context.Context, s string) error {
					return formschema.Publish(ctx, omniState, meta.ProviderID, s)
				},
				Logger: logger.With(zap.String("component", "form")),
			}

			providerSchema = refresher.Initial(cmd.Context())

			if cfg.formRefreshInterval > 0 {
				go refresher.Run(cmd.Context(), cfg.formRefreshInterval)
			}
		}

		ip, err := infra.NewProvider(meta.ProviderID, provisioner, infra.ProviderConfig{
			Name:        cfg.providerName,
			Description: cfg.providerDescription,
			Icon:        base64.RawStdEncoding.EncodeToString(icon),
			Schema:      providerSchema,
		})
		if err != nil {
			return fmt.Errorf("failed to create infra provider: %w", err)
		}

		// After NewProvider, which registers the machine resource type the
		// cleanup lists.
		if imageImport := vsphereConfig.VSphere.ImageImport; imageImport != nil && imageImport.DeletesUnusedImages() {
			go provisioner.RunImageCleanup(cmd.Context(), provider.StateMachineLister(omniState), logger)
		}

		logger.Info("starting infra provider")

		return ip.Run(
			cmd.Context(),
			logger,
			infra.WithState(omniState),
			// Given a state rather than an endpoint, Run cannot resolve installation
			// media on its own.
			infra.WithInstallationMediaResolver(func(
				ctx context.Context, talosVersion string, s schematic.Schematic, spec provision.MediaSpec,
			) (imagefactory.InstallationMedia, error) {
				return infra.EnsureInstallationMedia(ctx, omniClient, talosVersion, s, spec)
			}),
			infra.WithEncodeRequestIDsIntoTokens(),
			infra.WithConcurrency(cfg.provisionConcurrency),
			infra.WithHealthCheckFunc(provisioner.HealthCheck),
			infra.WithVersion(buildinfo.Version),
		)
	},
}

var cfg struct {
	omniAPIEndpoint       string
	serviceAccountKey     string
	serviceAccountKeyFile string
	providerName          string
	providerDescription   string
	configFile            string
	insecureSkipVerify    bool
	formDropdowns         bool
	formRefreshInterval   time.Duration
	provisionConcurrency  uint
}

// resolveServiceAccountKey returns the Omni service account key, given directly
// or read from a file. Surrounding whitespace in the file, such as a trailing
// line break, is ignored.
func resolveServiceAccountKey(key, keyFile string) (string, error) {
	if keyFile == "" {
		return key, nil
	}

	if key != "" {
		return "", fmt.Errorf("set the Omni service account key or its file, not both")
	}

	raw, err := os.ReadFile(keyFile)
	if err != nil {
		return "", fmt.Errorf("failed to read the Omni service account key file: %w", err)
	}

	key = strings.TrimSpace(string(raw))
	if key == "" {
		return "", fmt.Errorf("the Omni service account key file %q is empty", keyFile)
	}

	return key, nil
}

func main() {
	if err := app(); err != nil {
		os.Exit(1)
	}
}

func app() error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM)
	defer cancel()

	return rootCmd.ExecuteContext(ctx)
}

func init() {
	rootCmd.Flags().StringVar(&cfg.omniAPIEndpoint, "omni-api-endpoint", os.Getenv("OMNI_ENDPOINT"),
		"the endpoint of the Omni API, if not set, defaults to OMNI_ENDPOINT env var.")
	rootCmd.Flags().StringVar(&meta.ProviderID, "id", meta.ProviderID, "the id of the infra provider, it is used to match the resources with the infra provider label.")
	rootCmd.Flags().StringVar(&cfg.serviceAccountKey, "omni-service-account-key", os.Getenv("OMNI_SERVICE_ACCOUNT_KEY"), "Omni service account key, if not set, defaults to OMNI_SERVICE_ACCOUNT_KEY.")
	rootCmd.Flags().StringVar(&cfg.serviceAccountKeyFile, "omni-service-account-key-file", os.Getenv("OMNI_SERVICE_ACCOUNT_KEY_FILE"),
		"file holding the Omni service account key, such as a mounted secret; if not set, defaults to OMNI_SERVICE_ACCOUNT_KEY_FILE. "+
			"Use it instead of the key itself, which shows in the process environment.")
	rootCmd.Flags().StringVar(&cfg.providerName, "provider-name", "vsphere", "provider name as it appears in Omni")
	rootCmd.Flags().StringVar(&cfg.providerDescription, "provider-description", "vsphere infrastructure provider", "Provider description as it appears in Omni")
	rootCmd.Flags().BoolVar(&cfg.insecureSkipVerify, "insecure-skip-verify", false, "ignores untrusted certs on Omni side")
	rootCmd.Flags().BoolVar(&cfg.formDropdowns, "form-dropdowns", true,
		"fill the machine class form in Omni with the names in vCenter; Omni then only accepts those names")
	rootCmd.Flags().DurationVar(&cfg.formRefreshInterval, "form-refresh-interval", 5*time.Minute,
		"how often to refresh the names in the machine class form; 0 reads them only at start")
	rootCmd.Flags().UintVar(&cfg.provisionConcurrency, "provision-concurrency", 4,
		"how many machines the provider creates or removes at the same time")
	rootCmd.PersistentFlags().StringVar(&cfg.configFile, "config-file", "", "vsphere provider config")
}
