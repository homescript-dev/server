package main

import (
	"errors"
	"fmt"
	"homescript-server/internal/ai"
	"homescript-server/internal/api"
	"homescript-server/internal/config"
	"homescript-server/internal/devices"
	"homescript-server/internal/discovery"
	"homescript-server/internal/events"
	"homescript-server/internal/executor"
	"homescript-server/internal/geolocation"
	"homescript-server/internal/home"
	"homescript-server/internal/logger"
	"homescript-server/internal/modes"
	"homescript-server/internal/mqtt"
	"homescript-server/internal/rooms"
	"homescript-server/internal/scaffold"
	"homescript-server/internal/scenes"
	"homescript-server/internal/scheduler"
	"homescript-server/internal/storage"
	"homescript-server/internal/types"
	"homescript-server/internal/version"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

var (
	configPath     = "./config"
	dbPath         = "./data/state.db"
	mqttBroker     = "tcp://localhost:1883"
	mqttUser       = ""
	mqttPass       = ""
	logLevel       = "error"
	latitude       = 0.0
	longitude      = 0.0
	manualOverride = 30 * time.Minute
	apiListen      = "127.0.0.1:7878"
	apiToken       = ""

	aiProvider = "claude"
	aiModel    = ""
	aiURL      = "http://localhost:11434/v1"
	aiKey      = ""
	aiLanguage = "English"
)

func main() {
	rootCmd := &cobra.Command{
		Use:     "homescript-server",
		Short:   "Smart home automation server with Lua scripting",
		Version: version.Version,
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			// Initialize logger based on flag value
			level, err := logger.ParseLevel(logLevel)
			if err != nil {
				level = logger.ERROR
				log.Printf("Invalid log level '%s', using ERROR", logLevel)
			}
			logger.Init(level, true) // true = use colors
		},
	}

	rootCmd.PersistentFlags().StringVar(&configPath, "config", configPath, "Configuration directory path")
	rootCmd.PersistentFlags().StringVar(&dbPath, "db", dbPath, "Database file path")
	rootCmd.PersistentFlags().StringVar(&mqttBroker, "mqtt-broker", mqttBroker, "MQTT broker URL (tcp://host:port)")
	rootCmd.PersistentFlags().StringVar(&mqttUser, "mqtt-user", mqttUser, "MQTT username")
	rootCmd.PersistentFlags().StringVar(&mqttPass, "mqtt-pass", mqttPass, "MQTT password")
	rootCmd.PersistentFlags().StringVar(&logLevel, "log-level", logLevel, "Log level (debug, info, warn, error, critical)")
	rootCmd.PersistentFlags().Float64Var(&latitude, "latitude", latitude, "Latitude for sunrise/sunset (auto-detected if not set)")
	rootCmd.PersistentFlags().Float64Var(&longitude, "longitude", longitude, "Longitude for sunrise/sunset (auto-detected if not set)")

	rootCmd.PersistentFlags().StringVar(&apiListen, "api", apiListen, "Control API address for the console (empty disables)")
	rootCmd.PersistentFlags().StringVar(&apiToken, "api-token", os.Getenv("HOMESCRIPT_API_TOKEN"), "Control API bearer token (env HOMESCRIPT_API_TOKEN)")

	rootCmd.PersistentFlags().StringVar(&aiProvider, "ai-provider", aiProvider, "AI for automations and explanations: claude, local (OpenAI-compatible: Ollama, llama.cpp, LM Studio), none")
	rootCmd.PersistentFlags().StringVar(&aiModel, "ai-model", aiModel, "AI model (default claude-opus-5-5 for claude; required for local)")
	rootCmd.PersistentFlags().StringVar(&aiURL, "ai-url", aiURL, "Base URL of the local OpenAI-compatible server")
	rootCmd.PersistentFlags().StringVar(&aiKey, "ai-key", os.Getenv("HOMESCRIPT_AI_KEY"), "API key for the AI provider (env HOMESCRIPT_AI_KEY; claude also uses ANTHROPIC_API_KEY or `ant auth login`)")
	rootCmd.PersistentFlags().StringVar(&aiLanguage, "ai-language", aiLanguage, "Language of AI explanations")

	rootCmd.PersistentFlags().DurationVar(&manualOverride, "manual-override", manualOverride, "After a device is changed by hand, automations leave it alone this long (0 disables; per device: manual_override in devices.yaml)")

	rootCmd.AddCommand(runCmd())
	rootCmd.AddCommand(discoverCmd())
	rootCmd.AddCommand(consoleCmd())

	if err := rootCmd.Execute(); err != nil {
		logger.Critical("Fatal error: %v", err)
		os.Exit(1)
	}
}

func runCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the smart home server",
		Run: func(cmd *cobra.Command, args []string) {
			if err := runServer(); err != nil {
				logger.Critical("Server error: %v", err)
				os.Exit(1)
			}
		},
	}
}

func discoverCmd() *cobra.Command {
	var timeout int

	cmd := &cobra.Command{
		Use:   "discover",
		Short: "Discover devices and generate configuration",
		Run: func(cmd *cobra.Command, args []string) {
			if err := runDiscovery(time.Duration(timeout) * time.Second); err != nil {
				logger.Critical("Discovery error: %v", err)
				os.Exit(1)
			}
		},
	}

	cmd.Flags().IntVar(&timeout, "timeout", 15, "Discovery timeout in seconds")
	return cmd
}

func runDiscovery(timeout time.Duration) error {
	logger.Info("Starting device discovery...")

	// Connect to MQTT for discovery
	cfg := mqtt.Config{
		Broker:   mqttBroker,
		ClientID: "homescript-discovery",
		Username: mqttUser,
		Password: mqttPass,
	}

	mqttClient, err := mqtt.NewClient(cfg, nil, nil)
	if err != nil {
		return err
	}
	defer mqttClient.Disconnect()

	// Give MQTT connection time to stabilize
	logger.Debug("Waiting for MQTT connection to stabilize...")
	time.Sleep(2 * time.Second)

	// Create temporary device manager for HA config registration
	tempDeviceManager := devices.New(mqttClient.GetInternalClient(), nil)

	// Run discovery
	disc := discovery.New(mqttClient.GetInternalClient())
	disc.SetHAManager(tempDeviceManager.GetHAManager())
	discoveredDevices := disc.Discover(timeout)

	if len(discoveredDevices) == 0 {
		logger.Warn("No devices discovered")
		return nil
	}

	logger.Info("Discovered %d device(s)", len(discoveredDevices))

	// Generate devices.yaml
	devicesYAMLPath := configPath + "/devices/devices.yaml"
	if err := config.GenerateDevicesYAML(discoveredDevices, devicesYAMLPath); err != nil {
		return err
	}
	logger.Info("Generated: %s", devicesYAMLPath)

	// Save HA discovery configs
	haConfigsPath := configPath + "/devices/ha_configs.json"
	haConfigs := disc.GetHAConfigs()
	if len(haConfigs) > 0 {
		if err := config.SaveHAConfigs(haConfigs, haConfigsPath); err != nil {
			return err
		}
		logger.Info("Saved %d HA device config(s) to: %s", len(haConfigs), haConfigsPath)
	}

	// Generate script scaffolds
	if err := scaffold.GenerateScaffolds(discoveredDevices, configPath); err != nil {
		return err
	}
	logger.Info("Generated script scaffolds")

	logger.Info("Discovery complete!")
	return nil
}

func runServer() error {
	logger.Info("Starting Smart Home Server %s...", version.Version)
	started := time.Now()

	// Load device configuration
	devicesYAMLPath := configPath + "/devices/devices.yaml"
	deviceConfig, err := config.LoadDevicesYAML(devicesYAMLPath)
	if err != nil {
		logger.Error("Failed to load devices config: %v", err)
		logger.Info("Run 'homescript-server discover' first to generate configuration")
		return err
	}
	logger.Info("Loaded %d device(s)", len(deviceConfig.Devices))

	// Initialize storage
	store, err := storage.New(dbPath)
	if err != nil {
		return err
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error("Error closing storage: %v", err)
		}
	}()
	logger.Debug("Storage initialized")

	// Create the MQTT client (not connected yet): the device manager needs it.
	cfg := mqtt.Config{
		Broker:   mqttBroker,
		ClientID: "homescript-server-" + time.Now().Format("20060102150405"),
		Username: mqttUser,
		Password: mqttPass,
	}
	mqttClient := mqtt.New(cfg)

	// Initialize device manager with MQTT client
	deviceManager := devices.New(mqttClient.GetInternalClient(), deviceConfig.Devices)

	// Load and register HA discovery configs
	haConfigsPath := configPath + "/devices/ha_configs.json"
	haConfigs, err := config.LoadHAConfigs(haConfigsPath)
	if err != nil {
		logger.Warn("Failed to load HA configs: %v", err)
	} else if len(haConfigs) > 0 {
		haManager := deviceManager.GetHAManager()
		for deviceID, haConfig := range haConfigs {
			haManager.RegisterDevice(deviceID, haConfig)
		}
		logger.Info("Loaded %d HA device config(s)", len(haConfigs))
	}

	// Scenes: config/scenes/*.yaml
	sceneManager := scenes.New(filepath.Join(configPath, "scenes"))
	if err := sceneManager.Load(); err != nil {
		logger.Warn("Failed to load scenes: %v", err)
	} else if n := len(sceneManager.List()); n > 0 {
		logger.Info("Loaded %d scene(s)", n)
	}

	// Initialize executor with device manager and storage
	exec := executor.New(store, deviceManager, configPath)
	exec.SetScenes(sceneManager)
	pool := executor.NewPool(exec, 10, 100)

	// Initialize event router with worker pool
	router := events.New(configPath, pool)
	exec.SetRecorder(router.Journal())

	// Modes, rooms and the command path shared by scripts, links and the console.
	modeManager := modes.New(configPath)
	roomReader := rooms.New(configPath)
	deviceManager.SetManualDefault(manualOverride)
	homeCtl := &home.Home{
		Devices:   deviceManager,
		Scenes:    sceneManager,
		Modes:     modeManager,
		Rooms:     roomReader,
		Journal:   router.Journal(),
		RunScript: router.RunScript,
		Route:     router.RouteEvent,
	}
	exec.SetHome(homeCtl, roomReader, modeManager)
	router.ModeEventsDir = modeManager.EventsDir
	router.OnLink = func(ev *types.Event, link, target string) {
		runLink(homeCtl, modeManager, router, ev, link, target)
	}
	if cur := modeManager.Current(); cur != "" {
		logger.Info("Mode: %s", cur)
	}
	logger.Debug("Event router initialized")

	// Auto-detect location if coordinates not specified
	schedulerLatitude := latitude
	schedulerLongitude := longitude

	if latitude == 0.0 && longitude == 0.0 {
		logger.Info("No coordinates specified, attempting to detect location from IP...")
		if loc, err := geolocation.GetLocationByIP(); err == nil {
			schedulerLatitude = loc.Latitude
			schedulerLongitude = loc.Longitude
		} else {
			logger.Warn("Failed to detect location from IP: %v", err)
			logger.Warn("Sunrise/sunset events are disabled without coordinates")
		}
	}

	// Initialize scheduler for time-based events
	sched := scheduler.New(router, scheduler.Config{
		Latitude:  schedulerLatitude,
		Longitude: schedulerLongitude,
	})

	// Wire executor and scheduler before any script can run.
	exec.SetScheduler(sched)
	sched.SetExecutor(exec)
	sched.SetPersistence(store, router.RunScript)
	sched.SetStateGetter(deviceManager.Get)
	deviceManager.OnStateChange(sched.CheckWaiters)

	// Shutdown runs in reverse: MQTT (stop new events) -> scheduler -> pool -> storage.
	pool.Start()
	defer pool.Stop()
	logger.Debug("Worker pool started with 10 workers")

	sched.Start()
	defer sched.Stop()

	// Connect last: device subscriptions are made in OnConnect and route
	// events immediately.
	mqttClient.SetRouting(router, deviceManager)
	if err := mqttClient.Connect(); err != nil {
		return err
	}
	defer mqttClient.Disconnect()

	// Hot reload of devices.yaml, ha_configs.json and scenes.
	var reloadMu sync.Mutex
	reload := func() error {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		return reloadConfig(devicesYAMLPath, haConfigsPath, deviceManager, sceneManager, mqttClient)
	}
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		config.Watch([]string{devicesYAMLPath, haConfigsPath, sceneManager.Dir()}, 3*time.Second, stopWatch, func() {
			logger.Info("Configuration changed, reloading")
			if err := reload(); err != nil {
				logger.Error("Reload failed: %v", err)
			}
		})
	}()
	defer func() { close(stopWatch); <-watchDone }()

	assistant := ai.New(newAIProvider(), configPath, deviceManager, sceneManager, aiLanguage)
	if assistant.Enabled() {
		logger.Info("AI assistant: %s", assistant.Model())
	}

	// Control API for the console.
	if apiListen != "" {
		apiServer := api.New(api.Deps{
			Version:       version.Version,
			Started:       started,
			MQTTConnected: mqttClient.IsConnected,
			Devices:       deviceManager,
			Scheduler:     sched,
			Scenes:        sceneManager,
			Journal:       router.Journal(),
			Reload:        reload,
			RunScript:     router.RunScript,
			AI:            assistant,
			Home:          homeCtl,
			Rooms:         roomReader,
			Modes:         modeManager,
		}, apiToken)
		if err := apiServer.Start(apiListen); err != nil {
			logger.Error("Control API disabled: %v", err)
		} else {
			defer apiServer.Stop()
		}
	}

	logger.Info("Server is running. Press Ctrl+C to stop.")

	// Wait for interrupt signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	logger.Info("Shutting down...")
	return nil
}

// reloadConfig re-reads device and HA configs and scenes, then resyncs MQTT
// subscriptions. A broken devices.yaml leaves the current devices in place.
func reloadConfig(devicesPath, haPath string, dm *devices.Manager, sm *scenes.Manager, client *mqtt.Client) error {
	var errs []error

	cfg, err := config.LoadDevicesYAML(devicesPath)
	if err != nil {
		errs = append(errs, fmt.Errorf("devices: %w", err))
	} else {
		added, removed := dm.Reload(cfg.Devices)
		logger.Info("Devices reloaded: %d total, %d added, %d removed", len(cfg.Devices), added, removed)
	}

	if haConfigs, err := config.LoadHAConfigs(haPath); err != nil {
		errs = append(errs, fmt.Errorf("ha configs: %w", err))
	} else {
		dm.GetHAManager().ReplaceAll(haConfigs)
		logger.Info("HA configs reloaded: %d", len(haConfigs))
	}

	if err := sm.Load(); err != nil {
		errs = append(errs, err)
	} else {
		logger.Info("Scenes reloaded: %d", len(sm.List()))
	}

	if client.IsConnected() {
		if err := client.SubscribeToDevices(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// newAIProvider builds the configured AI provider (nil when disabled).
func newAIProvider() ai.Provider {
	switch strings.ToLower(aiProvider) {
	case "claude", "anthropic":
		return ai.NewClaude(aiModel, aiKey)
	case "local", "openai", "ollama":
		if aiModel == "" {
			logger.Warn("AI disabled: --ai-model is required for the local provider")
			return nil
		}
		return ai.NewLocal(aiURL, aiModel, aiKey)
	case "", "none", "off":
		return nil
	default:
		logger.Warn("AI disabled: unknown provider %q", aiProvider)
		return nil
	}
}

// runLink executes a link found in an event directory: a mode switches the
// mode, a scene is applied, a script is run. Links fired by device events
// (buttons, remotes) act for a person and override the manual priority.
func runLink(h *home.Home, mm *modes.Manager, router *events.Router, ev *types.Event, link, target string) {
	origin := home.Origin{EventID: ev.ID, Script: "link:" + link, Human: ev.Source == "device"}
	var err error
	if name, ok := mm.ModeOf(target); ok {
		err = h.SetMode(origin, name)
	} else if a, ok := modes.Classify(configPath, target); ok && a.Scene != "" {
		err = h.ApplyScene(origin, a.Scene)
	} else if ok && a.Script != "" {
		copyEv := *ev
		copyEv.CauseID = ev.ID
		err = router.RunScript(a.Script, &copyEv)
	} else {
		logger.Warn("Link %s: target is not a scene, mode or script", link)
		return
	}
	if err != nil {
		logger.Error("Link %s: %v", link, err)
	}
}
