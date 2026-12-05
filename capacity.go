package main

import (
	"context"
	"log/slog"
	"syscall"
)

// imageSizes reads each pool's image's disk size, by name, and the space
// the images take on this Mac together. An image whose size Tart can't
// tell is left out.
func imageSizes(ctx context.Context, log *slog.Logger, cfg *Config, tart *Tart) (disk map[string]int64, used int64) {
	disk = map[string]int64{}
	seen := map[string]bool{}
	for _, d := range cfg.Deployments {
		for _, p := range d.Pools {
			if seen[p.Image] {
				continue
			}
			seen[p.Image] = true
			size, u, err := tart.ImageSize(ctx, p.Image)
			if err != nil {
				log.Warn("Can't tell the image's disk size", slog.String("image", p.Image), slog.Any("error", err))
				continue
			}
			disk[p.Image] = size
			used += u
		}
	}
	return disk, used
}

// mostVMs is the most VMs the budgets let run at once, whatever their mix:
// the budgets over the smallest pool's memory and vCPUs, within the network
// slots, the macOS cap when every pool is macOS, and the pools' max_runners
// when every pool has one.
func mostVMs(cfg *Config, b HostBudget) int {
	minMem, minCPU, caps, capped, allMacOS := 0, 0, 0, true, true
	for _, d := range cfg.Deployments {
		for _, p := range d.Pools {
			need := cfg.Host.Demand(p, 0)
			if minMem == 0 || need.MemoryMB < minMem {
				minMem = need.MemoryMB
			}
			if minCPU == 0 || need.CPU < minCPU {
				minCPU = need.CPU
			}
			caps += p.MaxRunners
			capped = capped && p.MaxRunners > 0
			allMacOS = allMacOS && p.isMacOS()
		}
	}
	if minMem <= 0 || minCPU <= 0 {
		return 0
	}
	n := min(b.MemoryMB/minMem, b.VCPUs/minCPU, maxSlots)
	if allMacOS {
		n = min(n, b.MacOSVMs)
	}
	if capped {
		n = min(n, caps)
	}
	return n
}

// diskAtWorst is how much of Tart's filesystem VMs and new images could take
// with no disk budget: the most VMs at once, each growing to the largest
// disk any pool gives, plus room for a new copy of every image.
func diskAtWorst(cfg *Config, b HostBudget, imageBytes map[string]int64, imagesUsed int64) int64 {
	var charge int64
	for _, d := range cfg.Deployments {
		for _, p := range d.Pools {
			charge = max(charge, diskCharge(p, imageBytes[p.Image]))
		}
	}
	return int64(mostVMs(cfg, b))*charge + imagesUsed
}

// checkDiskBound warns when disk_budget_gb is 0 and the VMs could fill the
// filesystem Tart keeps them on: nothing then stops them before it's full.
func checkDiskBound(log *slog.Logger, cfg *Config, b HostBudget, imageBytes map[string]int64, imagesUsed int64) {
	if cfg.Host.DiskBudgetGB > 0 {
		return
	}
	for _, d := range cfg.Deployments {
		for _, p := range d.Pools {
			if diskCharge(p, imageBytes[p.Image]) == 0 {
				log.Warn("Can't tell how big the pool's VMs' disks can grow, so the disk check below leaves them out; set its disk_gb",
					slog.String("pool", d.Name+"/"+p.Name), slog.String("image", p.Image))
			}
		}
	}
	free, err := fsFree(tartHome())
	if err != nil {
		log.Warn("Can't tell how much disk Tart's directory has free", slog.Any("error", err))
		return
	}
	if worst := diskAtWorst(cfg, b, imageBytes, imagesUsed); worst > free {
		log.Warn("The VMs the budgets allow could fill Tart's disk; set disk_budget_gb to bound them",
			slog.String("dir", tartHome()), slog.Int("vms", mostVMs(cfg, b)),
			slog.Int64("worstGB", worst/1_000_000_000), slog.Int64("freeGB", free/1_000_000_000))
	}
}

// checkHoldBound warns about each deployment with no job_timeout while the
// host holds: a held VM waits for running jobs to end, and job_timeout is
// what bounds them.
func checkHoldBound(log *slog.Logger, cfg *Config) {
	if cfg.Host.HoldAfter.Duration <= 0 {
		return
	}
	for _, d := range cfg.Deployments {
		if d.JobTimeout.Duration <= 0 {
			log.Warn("A deployment has no job_timeout, so a hold can last as long as one of its jobs runs",
				slog.String("deployment", d.Name))
		}
	}
}

// fsFree is the space, in bytes, an unprivileged user can still write on the
// filesystem holding path.
func fsFree(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(uint64(st.Bavail) * uint64(st.Bsize)), nil
}
