package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/cloudogu/k8s-backup-operator/internal/cleanup"
	operatorconfig "github.com/cloudogu/k8s-backup-operator/internal/config"
	backupcontroller "github.com/cloudogu/k8s-backup-operator/internal/controller/backup"
	restorecontroller "github.com/cloudogu/k8s-backup-operator/internal/controller/restore"
	schedulecontroller "github.com/cloudogu/k8s-backup-operator/internal/controller/schedule"
	"github.com/cloudogu/k8s-backup-operator/internal/garbagecollection"
	"github.com/cloudogu/k8s-backup-operator/internal/metrics"
	"github.com/cloudogu/k8s-backup-operator/internal/scheduledbackup"
	operatortime "github.com/cloudogu/k8s-backup-operator/internal/time"
	blueprintv3 "github.com/cloudogu/k8s-blueprint-lib/v3/api/v3"
	componentv1 "github.com/cloudogu/k8s-component-lib/api/v1"
	doguv3beta1 "github.com/cloudogu/k8s-dogu-lib/v3/api/v3beta1"
	"github.com/cloudogu/k8s-registry-lib/repository"
	serviceaccountv2 "github.com/cloudogu/k8s-serviceaccount-lib/v2/api/v2"
	velerov1 "github.com/velero-io/velero/pkg/apis/velero/v1"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/log"
	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	k8sv1 "github.com/cloudogu/k8s-backup-lib/api/v1"
	// +kubebuilder:scaffold:imports
)

var (
	operatorCmd         = flag.NewFlagSet("operator", flag.ExitOnError)
	scheduledBackupCmd  = flag.NewFlagSet("scheduled-backup", flag.ExitOnError)
	garbageCollectorCmd = flag.NewFlagSet("gc", flag.ExitOnError)
)

var (
	scheme = runtime.NewScheme()
)

var (
	// Version of the application
	Version = "0.0.0"
)

var (
	leaseDuration = time.Second * 60
	renewDeadline = time.Second * 40
)

var (
	newAdditionalImageGetter    = schedulecontroller.NewOperatorImageGetter
	newGarbageCollectionManager = garbagecollection.NewManager
	newScheduledBackupManager   = scheduledbackup.NewManager
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(k8sv1.AddToScheme(scheme))
	utilruntime.Must(velerov1.AddToScheme(scheme))
	utilruntime.Must(blueprintv3.AddToScheme(scheme))
	utilruntime.Must(doguv3beta1.AddToScheme(scheme))
	utilruntime.Must(componentv1.AddToScheme(scheme))
	utilruntime.Must(serviceaccountv2.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	ctx := ctrl.SetupSignalHandler()

	operatorconfig.ConfigureLogger()

	metrics.RegisterMetrics()

	logger := log.FromContext(ctx).WithName("main")

	if len(os.Args) < 2 {
		fmt.Printf("expected one of the following subcommands:\n"+
			"  %s - start in operator mode, reconciling this operators custom resources\n"+
			"  %s - start in scheduled-backup mode, this is used by backup schedule cron jobs\n"+
			"  %s - start in garbage-collection mode, deleting backups according to the configured retention strategy\n",
			operatorCmd.Name(),
			scheduledBackupCmd.Name(),
			garbageCollectorCmd.Name())
		os.Exit(1)
	}

	switch os.Args[1] {
	case operatorCmd.Name():
		err := startOperator(ctx, operatorCmd, os.Args[2:])
		if err != nil {
			logger.Error(err, "failed to start operator")
			fmt.Printf("failed to start operator: %s\n", err.Error())
			os.Exit(1)
		}
	case scheduledBackupCmd.Name():
		err := startScheduledBackup(ctx, scheduledBackupCmd, os.Args[2:])
		if err != nil {
			logger.Error(err, "failed to create scheduled backup")
			fmt.Printf("failed to create scheduled backup: %s\n", err.Error())
			os.Exit(1)
		}
	case garbageCollectorCmd.Name():
		err := startGarbageCollector(ctx, garbageCollectorCmd, os.Args[2:])
		if err != nil {
			logger.Error(err, "failed to start garbage-collector")
			fmt.Printf("failed to start garbage-collector: %s\n", err.Error())
			os.Exit(1)
		}
	}
}

func startScheduledBackup(ctx context.Context, cmd *flag.FlagSet, args []string) error {
	restConfig := ctrl.GetConfigOrDie()
	namespace, err := operatorconfig.GetNamespace()
	if err != nil {
		return fmt.Errorf("unable to get current namespace: %w", err)
	}

	k8sClient, err := client.NewWithWatch(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("unable to create k8s client: %w", err)
	}

	options := parseScheduledBackupOptions(cmd, args)
	options.Namespace = namespace

	manager := newScheduledBackupManager(k8sClient, options)
	return manager.ScheduleBackup(ctx)
}

func parseScheduledBackupOptions(flags *flag.FlagSet, args []string) scheduledbackup.Options {
	options := scheduledbackup.Options{}
	flags.StringVar(&options.Name, "name", "", "The name of the schedule that triggers this backup. The final name of the backup will this name appended with a timestamp. Required.")
	flags.StringVar(&options.Provider, "provider", "", "The name of the provider that should be used for this backup. Default: velero.")

	// Ignore errors; flags is set to exit on errors
	_ = flags.Parse(args)
	return options
}

func startGarbageCollector(ctx context.Context, flags *flag.FlagSet, args []string) error {
	restConfig := ctrl.GetConfigOrDie()
	namespace, err := operatorconfig.GetNamespace()
	if err != nil {
		return fmt.Errorf("unable to get current namespace: %w", err)
	}

	k8sClient, err := client.NewWithWatch(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("unable to create k8s client: %w", err)
	}

	retentionStrategy := parseStrategyName(flags, args)

	gcManager := newGarbageCollectionManager(k8sClient, namespace, retentionStrategy)
	return gcManager.CollectGarbage(ctx)
}

func parseStrategyName(flags *flag.FlagSet, args []string) string {
	var strategyName string
	flags.StringVar(&strategyName, "strategy", "keepAll", "The retention strategy to decide which backups to delete and which to keep.")

	// Ignore errors; flags is set to exit on errors
	_ = flags.Parse(args)
	return strategyName
}

func startOperator(ctx context.Context, flags *flag.FlagSet, args []string) error {
	operatorConfig, err := operatorconfig.NewOperatorConfig(Version)
	if err != nil {
		return fmt.Errorf("unable to create operator config: %w", err)
	}

	options := getK8sManagerOptions(flags, args, operatorConfig)
	restConfig := ctrl.GetConfigOrDie()

	k8sManager, err := ctrl.NewManager(restConfig, options)
	if err != nil {
		return fmt.Errorf("unable to start manager: %w", err)
	}

	err = configureManager(ctx, k8sManager, operatorConfig)
	if err != nil {
		return fmt.Errorf("unable to configure manager: %w", err)
	}

	return startK8sManager(ctx, k8sManager)
}

func configureManager(ctx context.Context, k8sManager controllerManager, operatorConfig *operatorconfig.OperatorConfig) error {
	err := configureReconcilers(ctx, k8sManager, operatorConfig)
	if err != nil {
		return fmt.Errorf("unable to configure reconciler: %w", err)
	}

	err = addChecks(k8sManager)
	if err != nil {
		return fmt.Errorf("unable to add checks to the manager: %w", err)
	}

	return nil
}

func getK8sManagerOptions(flags *flag.FlagSet, args []string, operatorConfig *operatorconfig.OperatorConfig) ctrl.Options {
	controllerOpts := ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{operatorConfig.Namespace: {}},
		},
		WebhookServer:    webhook.NewServer(webhook.Options{Port: 9443}),
		LeaderElectionID: "e3f6c1a7.cloudogu.com",
		LeaseDuration:    &leaseDuration,
		RenewDeadline:    &renewDeadline,
		Metrics:          server.Options{BindAddress: ":8080"},
		Client: client.Options{
			Cache: &client.CacheOptions{
				// Read live: these drive irreversible decisions.
				DisableFor: []client.Object{
					&velerov1.BackupStorageLocation{},
					&appsv1.Deployment{},
					// Blueprints are optional. If we cache them, we'll get an error if the CRD does not exist.
					&blueprintv3.Blueprint{},
				},
			},
		},
	}
	controllerOpts = parseManagerFlags(flags, args, controllerOpts)

	return controllerOpts
}

func parseManagerFlags(flags *flag.FlagSet, args []string, ctrlOpts ctrl.Options) ctrl.Options {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	flags.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flags.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flags.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")

	// Ignore errors; flags is set to exit on errors
	_ = flags.Parse(args)

	ctrlOpts.Metrics = server.Options{BindAddress: metricsAddr}
	ctrlOpts.HealthProbeBindAddress = probeAddr
	ctrlOpts.LeaderElection = enableLeaderElection

	return ctrlOpts
}

func configureReconcilers(ctx context.Context, k8sManager controllerManager, operatorConfig *operatorconfig.OperatorConfig) error {
	var recorder eventRecorder = k8sManager.GetEventRecorder("k8s-backup-operator")

	k8sClient, err := client.NewWithWatch(k8sManager.GetConfig(), client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("unable to create k8s client: %w", err)
	}

	err = configureRestoreReconciler(k8sManager, k8sClient, recorder, operatorConfig)
	if err != nil {
		return fmt.Errorf("error setting up restore controller with manager: %w", err)
	}

	err = configureBackupReconcilers(k8sManager, recorder, operatorConfig)
	if err != nil {
		return fmt.Errorf("error setting up backup controller with manager: %w", err)
	}

	err = configureBackupScheduleReconciler(ctx, k8sManager, k8sClient, recorder, operatorConfig)
	if err != nil {
		return fmt.Errorf("error setting up backup schedule controller with manager: %w", err)
	}
	// +kubebuilder:scaffold:builder

	return nil
}

func configureBackupReconcilers(k8sManager controllerManager, recorder eventRecorder, operatorConfig *operatorconfig.OperatorConfig) error {
	k8sClient := k8sManager.GetClient()
	maintenanceModeAdapter := repository.NewMaintenanceModeAdapter("k8s-backup-operator", k8sClient, operatorConfig.Namespace)
	maintenanceGateway := backupcontroller.NewMaintenanceGateway(maintenanceModeAdapter)
	backupReconciler := backupcontroller.NewReconciler(k8sClient, recorder, maintenanceGateway, &operatortime.Clock{}, operatorConfig.BackupStorageName, operatorConfig.ProviderDeploymentName)

	requeueAfter := time.Duration(operatorConfig.RequeueTimeSeconds) * time.Second
	backupController := backupcontroller.NewController(k8sClient, backupReconciler, requeueAfter)
	err := backupController.SetupWithManager(k8sManager)
	if err != nil {
		return fmt.Errorf("error setting up backup controller with manager: %w", err)
	}

	veleroBackupReconciler := backupcontroller.NewVeleroBackupReconciler(k8sClient)
	veleroBackupController := backupcontroller.NewVeleroBackupController(k8sClient, veleroBackupReconciler)
	err = veleroBackupController.SetupWithManager(k8sManager)
	if err != nil {
		return fmt.Errorf("error setting up velero backup controller with manager: %w", err)
	}

	unitSyncController := backupcontroller.NewUnitSyncController(k8sClient)
	err = unitSyncController.SetupWithManager(k8sManager)
	if err != nil {
		return fmt.Errorf("error setting up unit backup sync controller with manager: %w", err)
	}

	return nil
}

func configureRestoreReconciler(k8sManager controllerManager, k8sClient client.WithWatch, recorder eventRecorder, operatorConfig *operatorconfig.OperatorConfig) error {
	cleanupManager := cleanup.NewManager(k8sClient, operatorConfig.Namespace)
	scaleManager := restorecontroller.NewScaleManager(k8sClient, operatorConfig.Namespace)
	sareProtector := restorecontroller.NewSAREProtector(k8sClient, operatorConfig.Namespace)

	requeueAfter := time.Duration(operatorConfig.RequeueTimeSeconds) * time.Second
	restoreReconciler := restorecontroller.NewRestoreReconciler(
		k8sClient,
		recorder,
		operatorConfig.Namespace,
		cleanupManager,
		scaleManager,
		sareProtector,
		requeueAfter,
		operatorConfig.BackupStorageName,
		operatorConfig.ProviderDeploymentName,
		time.Duration(operatorConfig.RestoreTimeoutMinutes)*time.Minute,
	)
	if err := restoreReconciler.SetupWithManager(k8sManager); err != nil {
		return fmt.Errorf("unable to create restore controller: %w", err)
	}
	return nil
}

func configureBackupScheduleReconciler(ctx context.Context, k8sManager controllerManager, k8sClient client.WithWatch, recorder eventRecorder, operatorConfig *operatorconfig.OperatorConfig) error {
	k8sClientSet, err := kubernetes.NewForConfig(k8sManager.GetConfig())
	if err != nil {
		return fmt.Errorf("unable to create k8s clientset: %w", err)
	}

	imageGetter := newAdditionalImageGetter(k8sClientSet, operatorConfig.Namespace)
	operatorImage, err := imageGetter.ImageForKey(ctx, operatorconfig.OperatorImageConfigmapNameKey)
	if err != nil {
		return fmt.Errorf("failed to get operator image: %w", err)
	}

	if err = schedulecontroller.NewController(k8sClient, recorder, operatorImage, operatorConfig.ImagePullSecrets).SetupWithManager(k8sManager); err != nil {
		return fmt.Errorf("unable to create backupSchedule controller: %w", err)
	}
	return nil
}

func addChecks(k8sManager controllerManager) error {
	if err := k8sManager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up health check: %w", err)
	}
	if err := k8sManager.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up ready check: %w", err)
	}

	return nil
}

func startK8sManager(ctx context.Context, k8sManager controllerManager) error {
	logger := log.FromContext(ctx).WithName("k8s-manager-start")
	logger.Info("starting manager")
	if err := k8sManager.Start(ctx); err != nil {
		return fmt.Errorf("problem running manager: %w", err)
	}

	return nil
}
