package core

import (
	"context"
	"strings"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/serial"
)

// RunDiscovery 阻塞运行启动扫描和周期扫描，直到 context 取消或 Runtime 停止。
// 系统枚举不支持 context；取消时不等其返回，最多留下一个枚举调用自然结束。
// 返回结果使用缓冲通道且取消后不会应用；同一运行循环不会重叠枚举。
func (rt *Runtime) RunDiscovery(ctx context.Context) {
	rt.mu.Lock()
	if rt.discoveryStarted {
		rt.mu.Unlock()
		return
	}
	rt.discoveryStarted = true
	discovery := rt.cfg.SerialDiscovery
	listPorts := rt.listPorts
	rt.mu.Unlock()
	if !discovery.Enabled {
		return
	}
	interval := discovery.ScanInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	for {
		if discoveryStopped(ctx, rt.stopCh) {
			return
		}
		type enumeration struct {
			ports []serial.PortInfo
			err   error
		}
		result := make(chan enumeration, 1)
		go func() {
			ports, err := listPorts()
			result <- enumeration{ports: ports, err: err}
		}()
		select {
		case <-ctx.Done():
			return
		case <-rt.stopCh:
			return
		case found := <-result:
			if discoveryStopped(ctx, rt.stopCh) {
				return
			}
			if found.err != nil {
				rt.pm.logger.Warn("serial discovery enumeration failed", "error", found.err)
			} else {
				rt.discoverPorts(ctx, found.ports)
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-rt.stopCh:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func discoveryStopped(ctx context.Context, stop <-chan struct{}) bool {
	select {
	case <-ctx.Done():
		return true
	case <-stop:
		return true
	default:
		return false
	}
}

func (rt *Runtime) discoverPorts(ctx context.Context, ports []serial.PortInfo) {
	seen := make(map[string]bool, len(ports))
	for _, p := range ports {
		// 只归一化大小写，不接受前导零、空白、路径或通配符。
		p.Device = strings.ToUpper(p.Device)
		if !validSerialDevice(p.Device) || seen[p.Device] {
			continue
		}
		seen[p.Device] = true
		if discoveryStopped(ctx, rt.stopCh) {
			return
		}
		if err := rt.discoverPort(ctx, p.Device); err != nil {
			rt.pm.logger.Warn("serial discovery mapping failed; will retry", "device", p.Device, "error", err)
		}
	}
}

func (rt *Runtime) discoverPort(ctx context.Context, device string) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	// 检查和添加共用配置事务锁；DELETE 成功返回后的扫描不能重建映射。
	if rt.stopped || discoveryStopped(ctx, rt.stopCh) || !rt.cfg.SerialDiscovery.Enabled || rt.suppressed[device] {
		return nil
	}
	if rt.pm.GetServer(device) != nil {
		return nil
	}
	port := config.PortConfig{Device: device}
	configured := false
	for _, p := range rt.cfg.Ports {
		if p.Device == device {
			port = p
			configured = true
			break
		}
	}
	// 已配置设备优先于排除列表，包括启动监听失败后的重试。
	if !configured {
		for _, excluded := range rt.cfg.SerialDiscovery.Exclude {
			if strings.EqualFold(excluded, device) {
				return nil
			}
		}
	}
	candidate, err := rt.merge(Additions{Ports: []config.PortConfig{port}})
	if err != nil {
		return err
	}
	_, err = rt.applyPorts(candidate, []config.PortConfig{port})
	return err
}
