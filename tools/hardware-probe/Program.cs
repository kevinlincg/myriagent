// 可在 macOS 驗證 Windows 採集程式的編譯與共用協定；Windows 上另實際取樣（不要求監控工具必定存在）。
using System.Reflection.Metadata;
using System.Reflection.PortableExecutable;
using Myriagent.Sync;
using Myriagent.SystemStatus;
using Newtonsoft.Json;
using Newtonsoft.Json.Serialization;

Console.OutputEncoding = new System.Text.UTF8Encoding(false);

static void Check(bool value, string message) { if (!value) throw new Exception(message); }
var hardware = new HardwareStats { Fans = [new("風扇 1", 0)], GpuUtil = 0, ActiveAgents = ["Codex · 1 個工作"], SwapUsed = 1024 };
Check(HardwareStatsRules.Check(hardware), "有效零應接受");
Check(!HardwareStatsRules.Check(hardware with { Fans = [new("風扇 1", -1)] }), "負轉速應拒絕");
Check(!HardwareStatsRules.Check(hardware with { CpuTemp = double.NaN }), "NaN 應拒絕");
Check(!HardwareStatsRules.Check(hardware with { GpuMemUsed = 1 }), "VRAM 不完整應拒絕");
Check(!HardwareStatsRules.Check(hardware with { Processes = [new("壞\n名稱", 1, 1)] }), "程序名稱應清理");
var stats = new DeviceStats(10, 1, 2, [], 0, 0, Hardware: hardware);
Check(DeviceStatsRules.Check(stats) is null, "DeviceStats 應接受硬體");
Check(DeviceStatsRules.Check(stats with { Hardware = hardware with { GpuUtil = 101 } }) is not null, "DeviceStats 應拒絕錯誤硬體");
var serializer = new JsonSerializerSettings { ContractResolver = new CamelCasePropertyNamesContractResolver() };
var copy = JsonConvert.DeserializeObject<DeviceStats>(JsonConvert.SerializeObject(stats, serializer), serializer)!;
var web = DeviceStatsRules.WebView(null, true, null, 1, 0, copy);
Check((double?)web["hardware"]?["fans"]?[0]?["rpm"] == 0, "轉送遺失零值／大小寫不相容");
Check((string?)web["hardware"]?["activeAgents"]?[0] == "Codex · 1 個工作", "轉送遺失工作數");
var sampler = new DeviceStatsSampler(() => new(0, 10, 0), () => (1L, 2L), "CPU", readHardware: () => hardware);
Check(sampler.Sample().Hardware == hardware, "採樣器遺失硬體資料");
var badSampler = new DeviceStatsSampler(() => null, () => (1L, 2L), "CPU", readHardware: () => throw new Exception());
Check(badSampler.Sample().Hardware is null, "感測器故障不應讓全部採樣失敗");
if (OperatingSystem.IsWindows())
{
    using var reader = new HardwareReader(); HardwareStats? sample = null;
    for (var i = 0; i < 60; i++) { sample = reader.Read(); if (sample?.DiskRead is not null && sample.DiskWrite is not null) break; await Task.Delay(500); }
    Check(sample is not null && HardwareStatsRules.Check(sample), "Windows 實際採集未完成");
    Check(sample!.DiskRead is not null && sample.DiskWrite is not null, "Windows PDH 磁碟速率未取得");
    Console.WriteLine(JsonConvert.SerializeObject(sample, serializer));
}
Console.WriteLine("硬體協定與 Windows 採集器編譯檢查通過");

var released = 0;
var disposableSampler = new DeviceStatsSampler(() => null, () => null, null, release: () => released++);
disposableSampler.Dispose(); disposableSampler.Dispose();
Check(released == 1, "資源只能釋放一次");

if (args.Length > 0)
{
    using var file = File.OpenRead(args[0]); using var pe = new PEReader(file);
    var metadata = pe.GetMetadataReader();
    var resources = metadata.ManifestResources.Select(r => metadata.GetString(metadata.GetManifestResource(r).Name)).ToHashSet();
    Check(resources.Contains("Web/index.html") && resources.Contains("Web/monitorrules.js"), "Windows 主程式遺失新版網頁資源");
    Console.WriteLine("Windows 網頁嵌入檢查通過");
}
