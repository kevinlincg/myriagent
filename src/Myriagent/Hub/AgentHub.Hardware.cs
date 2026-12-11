using Myriagent.Sync;

namespace Myriagent.Hub;

internal sealed partial class AgentHub
{
    private string[] hardwareAgentLabels = [];

    // 同步執行緒只讀不可變快照；對話字典仍只由 UI 執行緒列舉。
    internal DeviceStats WithHardwareWork(DeviceStats stats)
    {
        if (!disposed)
        {
            try
            {
                host.BeginInvoke(() =>
                {
                    if (disposed) return;
                    var labels = conversations.Values.Where(c => !c.IsReplica && (c.Running || ActivityBusy(c)))
                        .GroupBy(c => c.Meta.Provider.ToString()).OrderBy(g => g.Key, StringComparer.Ordinal)
                        .Take(5).Select(g => $"{g.Key} · {g.Count()} 個工作").ToArray();
                    Volatile.Write(ref hardwareAgentLabels, labels);
                });
            }
            catch (InvalidOperationException) { }
        }
        return stats with { Hardware = (stats.Hardware ?? new HardwareStats()) with { ActiveAgents = Volatile.Read(ref hardwareAgentLabels) } };
    }
}
