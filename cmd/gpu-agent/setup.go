package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/kardianos/service"

	"github.com/serverroom/gpu-marketplace/internal/agenterrors"
	"github.com/serverroom/gpu-marketplace/internal/autosetup"
	"github.com/serverroom/gpu-marketplace/internal/config"
	"github.com/serverroom/gpu-marketplace/internal/control"
	"github.com/serverroom/gpu-marketplace/internal/provisioner"
	"github.com/serverroom/gpu-marketplace/internal/vmrt"
)

// setupDaemon is the daemon's automatic setup, made once: its Run and its
// Keep (the retests) share it, so they never run at once.
func (a *gpuAgent) setupDaemon() *autosetup.Daemon {
	if a.setup == nil {
		a.setup = a.autoSetup()
	}
	return a.setup
}

// autoSetup is the daemon's automatic setup, over this agent's provisioner.
func (a *gpuAgent) autoSetup() *autosetup.Daemon {
	var errs autosetup.Problems
	if a.ops != nil {
		errs = a.ops.errs
	}
	runner := autosetup.Runner{
		Host:    vmrt.OSHost{},
		Arch:    runtime.GOARCH,
		DataDir: config.DataDir(),
		Version: version,
		Detect:  detectProvisioner,
		Log:     a.say,
	}
	onMachine(&runner)
	return &autosetup.Daemon{
		Errors:    errs,
		Runner:    runner,
		GOOS:      runtime.GOOS,
		ConfigDir: config.ConfigDir(),
		PID:       os.Getpid(),
		Prov:      a.prov,
		Report: func(c control.Capability) error {
			_, err := a.report(c)
			return err
		},
		Say:  a.say,
		Warn: a.warn,
	}
}

// setupSummary is the automatic setup's state in one line, for status/check.
func setupSummary() string {
	state := "on"
	if !autosetup.Enabled(config.ConfigDir()) {
		state = "off ('sudo gpu-agent setup --on' turns it on)"
	}
	last, err := autosetup.Load(vmrt.OSHost{}, config.DataDir())
	switch {
	case err != nil:
		return fmt.Sprintf("automatic setup is %s; its last run could not be read (%v)", state, err)
	case last == nil:
		return fmt.Sprintf("automatic setup is %s; it has not run on this machine", state)
	}
	return fmt.Sprintf("automatic setup is %s; its last run %s", state, autosetup.Describe(last))
}

func printSetup() {
	if hostsRentals() {
		fmt.Printf("Setup:        %s\n", setupSummary())
	}
}

// runSetup is `gpu-agent setup`: the automatic setup, run in the foreground
// with its output (for support), or switched on and off, or its last run shown.
func runSetup(svc service.Service, args []string) {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	status := fs.Bool("status", false, "print the last setup attempt and whether the automatic setup is on")
	off := fs.Bool("off", false, "turn the automatic setup off (the agent then waits for the manual commands)")
	on := fs.Bool("on", false, "turn the automatic setup back on")
	dataDir := fs.String("data-dir", "", "keep the rental base image and the rentals' disks on another disk, e.g. an NVMe on a board with a small eMMC (never an SD card)")
	rentalDisk := fs.Int("rental-disk-gb", -1, "the disk a rental gets, in GB, at most what is free less 20 GB (0: the agent's choice, up to 500 GB)")
	rentalMemory := fs.Int("rental-memory-gb", -1, "the most memory a rental gets, in GB, so the machine keeps the rest for its own system (0: the agent's choice, the machine's less a tenth)")
	fs.Parse(args)

	if !hostsRentals() {
		exitf("the rental runtime, and so its setup, runs on Linux and Windows only")
	}
	if *status {
		fmt.Println(setupSummary())
		return
	}
	if !isAdmin() {
		exitf("setup needs administrator rights: %s", adminHint("setup"))
	}
	if *dataDir != "" {
		runDataDir(svc, *dataDir)
		return
	}
	if *rentalDisk >= 0 {
		runRentalDisk(svc, *rentalDisk)
		return
	}
	if *rentalMemory >= 0 {
		runRentalMemory(svc, *rentalMemory)
		return
	}
	if *off || *on {
		if err := autosetup.SetEnabled(config.ConfigDir(), *on); err != nil {
			exitf("could not write %s: %v", autosetup.OptOutPath(config.ConfigDir()), err)
		}
		if *on {
			fmt.Println("The automatic setup is on. It runs at the agent's next start ('sudo gpu-agent stop && sudo gpu-agent start').")
		} else {
			fmt.Println("The automatic setup is off: the agent no longer installs packages, builds the rental image or runs a test boot by itself.")
			fmt.Println("A setup that is running now finishes; restarting the agent stops it. 'sudo gpu-agent setup' still runs it by hand.")
		}
		return
	}

	h := vmrt.OSHost{}
	p := detectProvisioner()
	if p.Capability().Ready {
		fmt.Println("This machine is ready to host a rental; there is nothing to set up.")
		return
	}
	spec, ok := p.RuntimeSpec()
	if !ok || p.RentalPresent() {
		exitf("a rental (or the leftover of one) is on this machine; the setup does not run beside it")
	}
	plan := autosetup.PlanFor(p.Findings(), autosetup.CanInstall(h, p), p.SelfInstalls())
	if len(plan.Human) > 0 {
		fmt.Println("This machine needs a person before it can be set up:")
		for _, r := range plan.Human {
			fmt.Printf("  - %s\n", r)
		}
		os.Exit(2)
	}
	release, err := vmrt.AcquireBusy(h, config.DataDir(), os.Getpid(), "setting this machine up")
	if err != nil {
		exitf("%v; 'gpu-agent setup --status' shows where it is", err)
	}

	fmt.Printf("This sets the machine up in %d step(s):\n", len(plan.Steps))
	for i, s := range plan.Steps {
		fmt.Printf("  %d. %s (about %s)\n", i+1, s.Doing(), s.Takes())
	}
	// A container test boot shares the GPU beside the desktop; only a microVM's
	// test rental takes it away from the screen.
	if spec.DesktopOnDemand && !p.IsContainer() {
		fmt.Println("The test rental takes the GPU: this machine's desktop closes during it (anything open on its screen closes")
		fmt.Println("with it) and comes back after it.")
	}
	fmt.Println()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runner := autosetup.Runner{
		Host:    h,
		Arch:    runtime.GOARCH,
		DataDir: config.DataDir(),
		Version: version,
		Detect:  detectProvisioner,
		Log:     func(format string, a ...interface{}) { fmt.Printf(format+"\n", a...) },
		OnStep: func(a autosetup.Attempt) {
			fmt.Printf("\n== Step %d of %d: %s ==\n", a.Step, len(a.Steps), a.CurrentStep().Doing())
		},
	}
	onMachine(&runner)
	a := runner.Begin(plan, spec.GPUs, autosetup.ByCommand)
	line := a.DriverLine()
	fmt.Printf("%s%s.\n", strings.ToUpper(line[:1]), line[1:])
	a = runner.Run(ctx, a)
	release()
	fmt.Println()
	errs := agenterrors.Open(config.DataDir())
	if a.Restart {
		errs.Raise(autosetup.AreaOf(a.CurrentStep()), autosetup.FailureLine(a), a.Error)
		fmt.Println("RESTART NEEDED: Windows must restart once to finish installing WSL 2.")
		fmt.Println("Restart Windows; the agent service carries on with the setup by itself when Windows starts again")
		fmt.Println("('gpu-agent setup --status' shows how far it is).")
		return
	}
	if !a.Passed {
		errs.Raise(autosetup.AreaOf(a.CurrentStep()), autosetup.FailureLine(a), a.Error)
		fmt.Printf("FAILED while %s (step %d of %d):\n  %s\n", a.CurrentStep().Doing(), a.Step, len(a.Steps), a.Error)
		os.Exit(2)
	}
	errs.Resolve(control.AreaSetup, "")
	errs.Resolve(control.AreaTestBoot, "")
	fmt.Println("PASSED: this machine is ready to host a rental.")
	if _, err := svc.Status(); err == nil {
		if err := service.Control(svc, "restart"); err == nil {
			fmt.Println("The agent service was restarted so it reports this machine as ready.")
		}
	}
}

// runRentalDisk is `gpu-agent setup --rental-disk-gb <n>`: the size of the
// encrypted disk each rental gets, chosen by the host instead of the agent's
// 500 GB ceiling, and never more than is free less 20 GB for the machine. It
// counts from the next rental on; the listing shows it once the agent reports
// again, so the service is restarted.
func runRentalDisk(svc service.Service, gb int) {
	p := detectProvisioner()
	if p.RentalPresent() {
		exitf("a rental (or the leftover of one, or a test boot) is on this machine; change the rental disk once it is gone")
	}
	if err := config.SetRentalDiskGB(gb); err != nil {
		exitf("setup --rental-disk-gb: could not record it (%v)", err)
	}
	spec, _ := detectProvisioner().RuntimeSpec()
	switch {
	case gb == 0:
		fmt.Printf("Each rental gets the agent's own disk size again: %d GB now (what is free, up to 500 GB).\n", spec.DiskGB)
	case spec.DiskGB < gb:
		fmt.Printf("Each rental gets %d GB: that is what is free in %s less 20 GB for the machine, short of the %d GB chosen. It grows to %d GB as space is freed.\n",
			spec.DiskGB, spec.Storage(), gb, gb)
	default:
		fmt.Printf("Each rental gets a %d GB encrypted disk from the next rental on.\n", spec.DiskGB)
	}
	if _, err := svc.Status(); err == nil {
		if err := service.Control(svc, "restart"); err == nil {
			fmt.Println("The agent service was restarted, so the listing shows the new size.")
		}
	}
}

// minRentalMemoryGB is the least memory a host can give a rental.
const minRentalMemoryGB = 4

// rentalMemoryOutcome is what `setup --rental-memory-gb <gb>` tells the host a
// rental now gets, given the spec as the agent now finds it.
func rentalMemoryOutcome(spec vmrt.Spec, gb int) string {
	got := float64(spec.GuestMemoryMB()) / 1024
	switch {
	case spec.Unified && gb > 0:
		return fmt.Sprintf("Recorded, but this machine's GPU uses its memory pool, so a rental keeps the agent's own %.0f GB: the GPU's memory is that pool.", got)
	case gb == 0:
		return fmt.Sprintf("Each rental gets the agent's own memory again: %.0f GB (the machine's less a tenth).", got)
	case got < float64(gb):
		return fmt.Sprintf("Each rental gets %.0f GB: that is the most the agent gives on this machine, under the %d GB chosen.", got, gb)
	default:
		return fmt.Sprintf("Each rental gets %d GB of memory from the next rental on; the machine keeps the rest for its own system.", gb)
	}
}

// runRentalMemory is `gpu-agent setup --rental-memory-gb <n>`: the most memory
// a rental gets, chosen by the host so the machine keeps what its own system
// uses (a laptop's desktop). It only lowers the agent's own figure, the
// machine's less a tenth, and never applies on a unified-memory machine, whose
// rental memory is its GPU's too. It counts from the next rental on; the
// listing shows it once the agent reports again, so the service is restarted.
func runRentalMemory(svc service.Service, gb int) {
	if gb != 0 && gb < minRentalMemoryGB {
		exitf("setup --rental-memory-gb: a rental needs at least %d GB (0 goes back to the agent's choice)", minRentalMemoryGB)
	}
	if gb > config.MaxRentalMemoryGB {
		exitf("setup --rental-memory-gb: %d GB is more than any machine has", gb)
	}
	p := detectProvisioner()
	if p.RentalPresent() {
		exitf("a rental (or the leftover of one, or a test boot) is on this machine; change the rental memory once it is gone")
	}
	if err := config.SetRentalMemoryGB(gb); err != nil {
		exitf("setup --rental-memory-gb: could not record it (%v)", err)
	}
	spec, _ := detectProvisioner().RuntimeSpec()
	fmt.Println(rentalMemoryOutcome(spec, gb))
	if _, err := svc.Status(); err == nil {
		if err := service.Control(svc, "restart"); err == nil {
			fmt.Println("The agent service was restarted, so the listing shows the new size.")
		}
	}
}

// runDataDir is `gpu-agent setup --data-dir <dir>`: the rental base image and
// the rentals' disks move to another disk (a board's small eMMC root, say),
// and the agent keeps them there from now on. The agent's state stays in its
// data directory.
func runDataDir(svc service.Service, dir string) {
	h := vmrt.OSHost{}
	p := detectProvisioner()
	if p.RentalPresent() {
		exitf("a rental (or the leftover of one, or a test boot) is on this machine; move the data once it is gone")
	}
	release, err := vmrt.AcquireBusy(h, config.DataDir(), os.Getpid(), "moving the rental data")
	if err != nil {
		exitf("%v; 'gpu-agent setup --status' shows where it is", err)
	}
	defer release()
	target, err := provisioner.StorageTarget(h, dir)
	if err != nil {
		exitf("setup --data-dir: %v", err)
	}
	from := config.StorageDir()
	if err := provisioner.MoveStorage(h, from, target); err != nil {
		exitf("setup --data-dir: %v", err)
	}
	if err := config.SetStorageDir(target); err != nil {
		exitf("setup --data-dir: could not record %s (%v)", target, err)
	}
	fmt.Printf("The rental base image and the rentals' disks now live in %s", target)
	if from != target {
		fmt.Printf(" (moved from %s)", from)
	}
	fmt.Println(".")
	if _, err := svc.Status(); err == nil {
		if err := service.Control(svc, "restart"); err == nil {
			fmt.Println("The agent service was restarted: it checks the machine again, and finishes its setup if anything is left.")
		}
	}
}
