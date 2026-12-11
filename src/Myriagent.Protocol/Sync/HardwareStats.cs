using Myriagent.Security;
using Newtonsoft.Json;
using Newtonsoft.Json.Linq;
using Newtonsoft.Json.Serialization;

namespace Myriagent.Sync;

// 選填硬體感測資料；null 表示系統未提供，與真實的 0 不同。與 Go 的 DeviceStats.hardware 相容。
internal sealed record HardwareStats
{
    public long AgeMs { get; init; }
    public double? CpuTemp { get; init; }
    public double? GpuTemp { get; init; }
    public double? GpuUtil { get; init; }
    public string? GpuName { get; init; }
    public long? GpuMemUsed { get; init; }
    public long? GpuMemTotal { get; init; }
    public IReadOnlyList<HardwareFan>? Fans { get; init; }
    public bool? Fanless { get; init; }
    public long? SwapUsed { get; init; }
    public string? MemoryPressure { get; init; }
    public double? MemoryStall { get; init; }
    public double? BatteryPct { get; init; }
    public bool? Ac { get; init; }
    public bool? Charging { get; init; }
    public double? PowerWatts { get; init; }
    public string? Thermal { get; init; }
    public long? DiskRead { get; init; }
    public long? DiskWrite { get; init; }
    public IReadOnlyList<HardwareProcess>? Processes { get; init; }
    public IReadOnlyList<string>? ActiveAgents { get; init; }
    public string? SensorNote { get; init; }
}
internal sealed record HardwareFan(string Name, double Rpm);
internal sealed record HardwareProcess(string Name, double Cpu, long MemBytes);

internal static class HardwareStatsRules
{
    private static bool Number(double? v, double lo, double hi) => v is null || double.IsFinite(v.Value) && v >= lo && v <= hi;
    private static bool Size(long? v, long hi) => v is null || v >= 0 && v <= hi;
    private static bool Text(string? s, int max) => string.IsNullOrEmpty(s) || LabelRules.IsClean(s, max);
    public static bool Check(HardwareStats? h)
    {
        if (h is null) return true;
        if (h.AgeMs is < 0 or > 3600000 || !Number(h.CpuTemp, -50, 150) || !Number(h.GpuTemp, -50, 150) || !Number(h.GpuUtil, 0, 100) || !Number(h.BatteryPct, 0, 100) || !Number(h.PowerWatts, 0, 10000) || !Number(h.MemoryStall, 0, 100)) return false;
        if (!Size(h.SwapUsed, DeviceStatsRules.MaxBytes) || !Size(h.GpuMemUsed, DeviceStatsRules.MaxBytes) || !Size(h.GpuMemTotal, DeviceStatsRules.MaxBytes) || !Size(h.DiskRead, DeviceStatsRules.MaxRate) || !Size(h.DiskWrite, DeviceStatsRules.MaxRate)) return false;
        if ((h.GpuMemUsed is null) != (h.GpuMemTotal is null) || h.GpuMemTotal is not null && (h.GpuMemTotal <= 0 || h.GpuMemUsed > h.GpuMemTotal)) return false;
        if (!Text(h.GpuName, 80) || !Text(h.SensorNote, 120) || h.Fans?.Count > 8 || h.Processes?.Count > 5 || h.ActiveAgents?.Count > 5) return false;
        if (h.MemoryPressure is not (null or "" or "normal" or "warning" or "critical") || h.Thermal is not (null or "" or "nominal" or "fair" or "serious" or "critical")) return false;
        if (h.Fans?.Any(f => f is null || string.IsNullOrEmpty(f.Name) || !Text(f.Name, 40) || !Number(f.Rpm, 0, 50000)) == true) return false;
        if (h.Processes?.Any(p => p is null || string.IsNullOrEmpty(p.Name) || !Text(p.Name, 80) || !Number(p.Cpu, 0, 409600) || !Size(p.MemBytes, DeviceStatsRules.MaxBytes)) == true) return false;
        return h.ActiveAgents?.All(s => !string.IsNullOrEmpty(s) && Text(s, 80)) != false;
    }
    public static JToken Web(HardwareStats? h) => h is null ? JValue.CreateNull() : JObject.FromObject(h,
        JsonSerializer.Create(new JsonSerializerSettings { ContractResolver = new CamelCasePropertyNamesContractResolver() }));
}
