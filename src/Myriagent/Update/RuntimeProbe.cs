namespace Myriagent.Update;

internal interface IRuntimeProbe
{
    bool HasAtLeast(string name, ReleaseVersion version);

    /// <summary>執行中的程序載入的 .NET 已被移除（.NET 更新時刪掉了舊的修補版）時是哪一版；都還在是 null（RuntimeRules.RemovedRuntime）</summary>
    string? RemovedRuntime => null;

    /// <summary>
    /// 現在重新啟動 app，新的程序起得來（RuntimeRules.ReplacementReady）：.NET 更新先移除舊版、過一陣子才裝好新版，中間這段沒有可用的 .NET。
    /// 只在 RemovedRuntime 不是 null 時才有意義
    /// </summary>
    bool ReplacementReady => true;
}
