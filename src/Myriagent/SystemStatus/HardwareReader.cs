using System.Diagnostics;
using System.Globalization;
using System.Management;
using System.Runtime.InteropServices;
using Myriagent.Sync;

namespace Myriagent.SystemStatus;

// Windows 額外硬體資訊：唯讀現有監控工具的 WMI 與 Win32／PDH，不裝驅動、不提權。
internal sealed class HardwareReader : IDisposable
{
    private readonly object gate = new();
    private HardwareStats? latest;
    private long takenAt;
    private bool busy, disposed;
    private PdhQuery? query;
    private IntPtr? diskRead, diskWrite;
    private bool queryOpened;

    public HardwareStats? Read()
    {
        lock (gate)
        {
            if (disposed) return null;
            if (!busy && (takenAt == 0 || Stopwatch.GetElapsedTime(takenAt).TotalSeconds >= 5))
            {
                busy = true;
                _ = Task.Run(() =>
                {
                    HardwareStats? snapshot = null;
                    try { snapshot = Collect(); } catch { }
                    lock (gate)
                    {
                        latest = HardwareStatsRules.Check(snapshot) ? snapshot : null;
                        takenAt = Stopwatch.GetTimestamp(); busy = false;
                        if (disposed) query?.Dispose();
                    }
                });
            }
            return latest is null ? null : latest with { AgeMs = Math.Max(0, (long)Stopwatch.GetElapsedTime(takenAt).TotalMilliseconds) };
        }
    }

    public void Dispose()
    {
        lock (gate) { if (disposed) return; disposed = true; if (!busy) query?.Dispose(); }
    }

    private HardwareStats Collect()
    {
        bool? ac = null, charging = null; double? battery = null;
        if (GetSystemPowerStatus(out var status))
        {
            ac = status.AcLineStatus <= 1 ? status.AcLineStatus == 1 : null;
            if (status.BatteryFlag != 255 && (status.BatteryFlag & 128) == 0)
            {
                if (status.BatteryLifePercent <= 100) battery = status.BatteryLifePercent;
                charging = (status.BatteryFlag & 8) != 0;
            }
        }
        var ready = queryOpened;
        if (!queryOpened)
        {
            queryOpened = true; query = PdhQuery.Open();
            diskRead = query?.AddCounter(@"\PhysicalDisk(*)\Disk Read Bytes/sec");
            diskWrite = query?.AddCounter(@"\PhysicalDisk(*)\Disk Write Bytes/sec");
            query?.Collect();
        }
        long? Rate(IntPtr? counter)
        {
            if (counter is not { } c || query is null) return null;
            var values = query.Read(c).Where(v => v.Instance.Equals("_Total", StringComparison.OrdinalIgnoreCase)).ToArray();
            return values.Length == 1 && double.IsFinite(values[0].Value) && values[0].Value >= 0 && values[0].Value <= DeviceStatsRules.MaxRate ? (long)values[0].Value : null;
        }
        var collected = ready && query?.Collect() == true;
        var fans = new List<HardwareFan>(); double? gpuTemp = null, watts = null;
        foreach (var ns in new[] { @"root\LibreHardwareMonitor", @"root\OpenHardwareMonitor" })
        {
            try
            {
                Query(ns, "SELECT Name, SensorType, Value, Parent FROM Sensor", row =>
                {
                    var name = Convert.ToString(row["Name"], CultureInfo.InvariantCulture) ?? "";
                    var type = row["SensorType"] as string;
                    if (!double.TryParse(Convert.ToString(row["Value"], CultureInfo.InvariantCulture), CultureInfo.InvariantCulture, out var value) || !double.IsFinite(value)) return;
                    if (type == "Fan" && value is >= 0 and <= 50000 && fans.Count < 8)
                    {
                        var clean = Myriagent.Security.LabelRules.Clean(name, 40);
                        if (!string.IsNullOrEmpty(clean)) fans.Add(new(clean, value));
                    }
                    var parent = row["Parent"] as string ?? "";
                    if (type == "Temperature" && parent.Contains("gpu", StringComparison.OrdinalIgnoreCase) && value is > 0 and <= 150) gpuTemp = Math.Max(gpuTemp ?? value, value);
                    if (type == "Power" && name.Equals("System", StringComparison.OrdinalIgnoreCase) && value is >= 0 and <= 10000) watts = value;
                });
            }
            catch { }
            if (fans.Count > 0) break;
        }
        long? swap = null;
        try
        {
            long total = 0;
            Query(@"root\CIMV2", "SELECT CurrentUsage FROM Win32_PageFileUsage", row => total += Convert.ToInt64(row["CurrentUsage"], CultureInfo.InvariantCulture) * 1048576);
            if (total is >= 0 and <= DeviceStatsRules.MaxBytes) swap = total;
        }
        catch { }
        return new HardwareStats
        {
            Ac = ac, Charging = charging, BatteryPct = battery, Fans = fans, GpuTemp = gpuTemp,
            PowerWatts = watts, SwapUsed = swap, DiskRead = collected ? Rate(diskRead) : null, DiskWrite = collected ? Rate(diskWrite) : null,
            Processes = ReadProcesses(), MemoryPressure = Pressure(),
            SensorNote = fans.Count == 0 ? "風扇／GPU 溫度需硬體監控工具提供" : null,
        };
    }
    private static void Query(string ns, string sql, Action<ManagementBaseObject> read)
    {
        using var search = new ManagementObjectSearcher(new ManagementScope(ns, new ConnectionOptions { Timeout = TimeSpan.FromSeconds(1) }), new ObjectQuery(sql), new System.Management.EnumerationOptions { Timeout = TimeSpan.FromSeconds(1), ReturnImmediately = true });
        using var rows = search.Get(); var count = 0;
        foreach (ManagementBaseObject row in rows) { using (row) { read(row); } if (++count >= 256) break; }
    }
    private static IReadOnlyList<HardwareProcess> ReadProcesses()
    {
        var result = new List<HardwareProcess>();
        foreach (var p in Process.GetProcesses())
        {
            using (p) try
            {
                if (p.Id == 0) continue;
                var elapsed = (DateTime.UtcNow - p.StartTime.ToUniversalTime()).TotalSeconds;
                var cpu = elapsed > 0 ? p.TotalProcessorTime.TotalSeconds * 100 / elapsed : 0;
                var name = Myriagent.Security.LabelRules.Clean(p.ProcessName, 80);
                if (double.IsFinite(cpu) && cpu is >= 0 and <= 409600 && p.WorkingSet64 is >= 0 and <= DeviceStatsRules.MaxBytes && !string.IsNullOrEmpty(name)) result.Add(new(name, cpu, p.WorkingSet64));
            } catch { }
        }
        return result.OrderByDescending(p => p.Cpu).Take(5).ToArray();
    }
    private static string? Pressure()
    {
        // Windows 原生低／高記憶體通知；中間區間不臆測成「偏高」。
        for (uint kind = 0; kind <= 1; kind++)
        {
            var handle = CreateMemoryResourceNotification(kind);
            if (handle == IntPtr.Zero || handle == new IntPtr(-1)) continue;
            try { if (QueryMemoryResourceNotification(handle, out var set) && set) return kind == 0 ? "critical" : "normal"; }
            finally { CloseHandle(handle); }
        }
        return null;
    }
    [StructLayout(LayoutKind.Sequential)] private struct PowerStatus { public byte AcLineStatus, BatteryFlag, BatteryLifePercent, SystemStatusFlag; public uint BatteryLifeTime, BatteryFullLifeTime; }
    [DllImport("kernel32.dll")] [return: MarshalAs(UnmanagedType.Bool)] private static extern bool GetSystemPowerStatus(out PowerStatus status);
    [DllImport("kernel32.dll")] private static extern IntPtr CreateMemoryResourceNotification(uint kind);
    [DllImport("kernel32.dll")] [return: MarshalAs(UnmanagedType.Bool)] private static extern bool QueryMemoryResourceNotification(IntPtr handle, [MarshalAs(UnmanagedType.Bool)] out bool set);
    [DllImport("kernel32.dll")] [return: MarshalAs(UnmanagedType.Bool)] private static extern bool CloseHandle(IntPtr handle);
}
