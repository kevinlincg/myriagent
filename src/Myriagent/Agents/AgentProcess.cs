using System.ComponentModel;
using System.Diagnostics;
using System.Runtime.InteropServices;
using System.Text;
using System.Text.RegularExpressions;
using Myriagent.Core;

namespace Myriagent.Agents;

/// <summary>啟動代理 CLI 的方式：執行檔＋前置參數（npm 安裝是 node＋js 檔）</summary>
internal sealed record AgentLauncher(string FileName, IReadOnlyList<string> PrefixArguments);

/// <summary>
/// 代理 CLI 子程序：stdin 寫 JSON 行、stdout 逐行回呼、stderr 留尾段給錯誤訊息。
/// stdin 一律無 BOM 的 UTF-8（BOM 會讓第一行 JSON 解析失敗）；換行固定 \n。
/// 程序加入 app 的工作物件（app 結束或當掉時自動結束代理程序），關閉時先關 stdin 讓 CLI 正常收尾、逾時才結束程序樹。
/// </summary>
internal sealed partial class AgentProcess : IDisposable
{
    private const int StderrTailLines = 40;

    private readonly IBackend backend;
    private readonly SemaphoreSlim writeLock = new(1, 1);
    private readonly Queue<string> stderrTail = new();
    private readonly TaskCompletionSource<int?> exited = new(TaskCreationOptions.RunContinuationsAsynchronously);
    private int disposed;
    private long pipeBytes;

    /// <summary>兩條讀取執行緒（BeginReading 之後才有）：放開程序時等它們把已收到的整行交完</summary>
    private Task? stdoutReader;
    private Task? stderrReader;

    /// <summary>正在放開或已經放開（DetachAsync）：讀取結束不是程序結束，不回報 Exited</summary>
    private int detaching;
    private int exitReported;

    /// <summary>stdout 的每一行（在背景執行緒呼叫）</summary>
    public event Action<AgentProcess, string>? LineReceived;

    /// <summary>stderr 的每一行（在背景執行緒呼叫；同時照常記進錯誤尾段）：agy 沒登入時的提示印在這裡，會話要立刻知道</summary>
    public event Action<AgentProcess, string>? StderrReceived;

    /// <summary>程序結束（stdout 讀完之後才觸發，確保最後幾行已處理）</summary>
    public event Action<AgentProcess, int?>? Exited;

    private AgentProcess(IBackend backend)
    {
        this.backend = backend;
    }

    /// <summary>這個程序是經代理主機開的（<see cref="IAgentProcessHost"/>）；直接開的是 false</summary>
    public bool Hosted => backend is HostedBackend;

    public int ProcessId { get; private set; }

    /// <summary>
    /// 這個程序實例的識別（Guid N 格式）：每次啟動都不同，app 重開後也不會和存檔裡的舊值撞號（所以不用遞增的整數）。
    /// 會話以它當 IAgentSession.ProcessInstance；核准卡的有效範圍就是產生它的實例（AgentChatItem.ProcessInstance）
    /// </summary>
    public string InstanceId { get; private init; } = Guid.NewGuid().ToString("N");

    public bool HasExited => exited.Task.IsCompleted;

    public Task<int?> ExitTask => exited.Task;

    /// <summary>
    /// app 與這個程序之間經過管線的位元組累計：stdout、stderr 讀到的加上 stdin 寫入的（UTF-8，每行含換行）。
    /// 對話框的資料流燈；程序樹的 I/O 計數器也含這些，硬碟燈扣掉它（web-protocol 的 activity）。任何執行緒都可讀
    /// </summary>
    public long PipeBytes => Interlocked.Read(ref pipeBytes);

    private void CountPipe(string line) => Interlocked.Add(ref pipeBytes, Encoding.UTF8.GetByteCount(line) + 1);

    /// <summary>接回時重播到這個 stdout 位移為止的行不算進 PipeBytes（上一個 app 已經算過）；-1＝沒有重播</summary>
    private long replayUntil = -1;

    /// <summary>
    /// stdout 讀到哪裡（經代理主機開的程序：剛交給 LineReceived 的那一行結束的位移，從程序啟動起算的位元組數）；直接開的程序是 -1。
    /// 只在 LineReceived 的處理裡讀才有意義（同一條讀取執行緒）
    /// </summary>
    public long StdoutOffset => backend is HostedBackend hosted ? hosted.Process.Output.ConsumedOffset : -1;

    /// <summary>主機留著這個 stdout 位移之後的輸出、不確認（會話的檢查點；見 HostedProcess.HoldOutputFrom）。直接開的程序不做事</summary>
    public void HoldOutputFrom(long offset)
    {
        if (backend is HostedBackend hosted && offset >= 0)
            hosted.Process.HoldOutputFrom(offset);
    }

    /// <summary>主機目前留著的 stdout 起點；-1＝沒有（直接開的程序、沒設過、量太大被放掉）</summary>
    public long OutputHeldFrom => backend is HostedBackend hosted ? hosted.Process.OutputHeldFrom : -1;

    /// <summary>燈號來源（IAgentSession.ActivitySource）；程序已結束回 null</summary>
    public AgentActivitySource? Activity => HasExited ? null : new AgentActivitySource(ProcessId, InstanceId, PipeBytes);

    /// <summary>啟動失敗時的重試間隔（CLI 換檔的空窗：Claude 兩次改名之間約 1 毫秒；npm 從舊版退役到新版解壓完成之間）</summary>
    internal static readonly IReadOnlyList<TimeSpan> StartRetryDelays = new[] { TimeSpan.FromMilliseconds(500), TimeSpan.FromSeconds(1), TimeSpan.FromSeconds(2) };

    /// <summary>
    /// 同 Start，但遇到 CLI 換檔空窗造成的暫時失敗（IsTransientStartFailure）以 0.5／1／2 秒退避重試；其他錯誤與重試用完照常丟出。
    /// npm 版 Codex 在安裝空窗的「Missing optional dependency」是 node 啟動後才結束，不在這裡處理
    /// </summary>
    public static Task<AgentProcess> StartWithRetryAsync(
        AgentLauncher launcher,
        IEnumerable<string> arguments,
        string workingDirectory,
        Action<IDictionary<string, string?>>? configureEnvironment,
        CancellationToken cancellationToken = default,
        bool joinJob = true,
        IAgentProcessHost? host = null)
    {
        var args = arguments.ToList();
        return RetryTransientStartAsync(() => Start(launcher, args, workingDirectory, configureEnvironment, joinJob, host), StartRetryDelays, cancellationToken);
    }

    /// <summary>重試的骨架（測試注入啟動函式與間隔）：暫時失敗就等下一個間隔再試，間隔用完後的失敗原樣丟出</summary>
    internal static async Task<T> RetryTransientStartAsync<T>(Func<T> start, IReadOnlyList<TimeSpan> delays, CancellationToken cancellationToken)
    {
        for (int attempt = 0; ; attempt++)
        {
            try
            {
                return start();
            }
            catch (Exception ex) when (attempt < delays.Count && IsTransientStartFailure(ex))
            {
                Debug.WriteLine($"[AgentProcess] 啟動暫時失敗（{ex.Message}），{delays[attempt].TotalSeconds:0.#} 秒後重試");
            }
            await Task.Delay(delays[attempt], cancellationToken).ConfigureAwait(false);
        }
    }

    /// <summary>啟動程序的暫時失敗：找不到執行檔（2）或路徑（3）、檔案被其他程序占用（32）——CLI 正在換檔時會短暫出現</summary>
    internal static bool IsTransientStartFailure(Exception ex)
        => ex is Win32Exception { NativeErrorCode: 2 or 3 or 32 };

    /// <summary>
    /// 只給測試：沒有指定主機的啟動也經這個主機（測試專案在 MYRIAGENT_TEST_VIA_HOST=1 時設定，讓既有的假 CLI 與真的 CLI 測試整批改走主機，
    /// 驗證經主機開的程序和直接開的行為一樣）。app 不設它——主機一律由中樞經 AgentSessionSettings.ProcessHost 交給會話
    /// </summary>
    internal static IAgentProcessHost? AmbientHostForTests { get; set; }

    /// <summary>
    /// 啟動程序。configureEnvironment 調整子程序的環境變數（帳戶的設定資料夾、剝除 API Key…）。
    /// 事件要在 BeginReading 之前掛好，才不會漏掉最早的輸出。
    /// </summary>
    public static AgentProcess Start(
        AgentLauncher launcher,
        IEnumerable<string> arguments,
        string workingDirectory,
        Action<IDictionary<string, string?>>? configureEnvironment,
        bool joinJob = true,
        IAgentProcessHost? host = null)
    {
        // 經代理主機開（對話的 CLI；中樞接上主機時才會帶 host）。主機用不了就照舊直接開——對話不能因為主機開不起來就用不了
        host ??= AmbientHostForTests;
        if (host != null && joinJob)
        {
            try
            {
                return StartHosted(host, launcher, arguments, workingDirectory, configureEnvironment);
            }
            catch (AgentHostUnavailableException ex)
            {
                Log.Warn($"代理主機用不了，改成直接開程序：{ex.Message}");
            }
        }

        var utf8 = new UTF8Encoding(encoderShouldEmitUTF8Identifier: false);
        var psi = new ProcessStartInfo
        {
            FileName = launcher.FileName,
            WorkingDirectory = workingDirectory,
            UseShellExecute = false,
            CreateNoWindow = true,
            RedirectStandardInput = true,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
            StandardInputEncoding = utf8,
            StandardOutputEncoding = utf8,
            StandardErrorEncoding = utf8,
        };
        foreach (var argument in launcher.PrefixArguments.Concat(arguments))
            psi.ArgumentList.Add(argument);
        configureEnvironment?.Invoke(psi.Environment);

        var process = new Process { StartInfo = psi, EnableRaisingEvents = false };
        if (!process.Start())
            throw new InvalidOperationException($"無法啟動 {launcher.FileName}");

        var agentProcess = new AgentProcess(new LocalBackend(process)) { ProcessId = process.Id };
        // joinJob＝false：不跟著 app 結束（CLI 代查用量時可能正在換發權杖，ClaudeControlClient）
        if (joinJob)
            ChildProcessJob.TryAssign(process);
        return agentProcess;
    }

    /// <summary>
    /// 經代理主機開：環境變數照直接開的算法（這個程序的環境套上 configureEnvironment）算好整份交給主機，主機不帶自己的
    /// </summary>
    private static AgentProcess StartHosted(IAgentProcessHost host, AgentLauncher launcher, IEnumerable<string> arguments, string workingDirectory,
        Action<IDictionary<string, string?>>? configureEnvironment)
    {
        // ProcessStartInfo.Environment 的初值就是這個程序目前的環境（不分大小寫的字典），和直接開程序時子程序拿到的一樣
        var environment = new ProcessStartInfo().Environment;
        configureEnvironment?.Invoke(environment);
        var pairs = environment.Where(pair => pair.Value != null).Select(pair => new KeyValuePair<string, string>(pair.Key, pair.Value!)).ToList();
        var hosted = host.Spawn(launcher.FileName, launcher.PrefixArguments.Concat(arguments).ToList(), workingDirectory, pairs);
        return new AgentProcess(new HostedBackend(hosted)) { ProcessId = hosted.ProcessId };
    }

    /// <summary>
    /// 開始讀 stdout／stderr（事件掛好後呼叫）。各用一條專用的背景執行緒同步讀（<see cref="PipeReadThread"/>）：
    /// 以前的 ReadLineAsync 在程序的整個生命期各佔一條執行緒集區的執行緒，十幾個閒置的 CLI 程序就把集區佔滿
    /// </summary>
    public void BeginReading()
    {
        stderrReader = PipeReadThread.Start($"agent {ProcessId} stderr", ReadStderr);
        stdoutReader = PipeReadThread.Start($"agent {ProcessId} stdout", ReadStdout);
    }

    /// <summary>這個程序放得開、之後接得回（經主機開的，而且主機會在 app 交棒後保留程序）</summary>
    public bool CanDetach => backend is HostedBackend { Process.CanDetach: true } && !HasExited && Volatile.Read(ref disposed) == 0;

    /// <summary>
    /// 放開這個程序、不結束它（app 換版時留給新的 app 接回；設計 docs/plans/2026-11-26-agent-host.md 3.3）：請主機先不再送輸出，
    /// 把已經收到的整行都交給 LineReceived 之後回傳接回要用的狀態。之後這個物件不能再用（不會發 Exited）。
    /// 回 null＝放不開（不是經主機開的、主機是舊版、程序剛好結束、逾時）：這個物件照舊可用，呼叫端照原本的方式處理。
    /// 呼叫端要確定沒有寫到一半的 stdin、這段期間也不再寫
    /// </summary>
    public async Task<AgentProcessDetachState?> DetachAsync(TimeSpan timeout)
    {
        if (backend is not HostedBackend hosted || !CanDetach || stdoutReader == null || stderrReader == null)
            return null;
        Volatile.Write(ref detaching, 1);
        bool released = false;
        try
        {
            released = await hosted.Process.DetachAsync(timeout).ConfigureAwait(false);
            if (released)
            {
                // 兩條讀取執行緒把已收到的整行交完（行的處理者不該卡住；真的卡住就當成放開失敗，由呼叫端結束這個程序）
                var drained = Task.WhenAll(stdoutReader, stderrReader);
                if (await Task.WhenAny(drained, Task.Delay(timeout)).ConfigureAwait(false) != drained)
                {
                    Log.Warn($"放開程序 {ProcessId} 時輸出沒有在時限內處理完");
                    Kill();
                    return null;
                }
                Interlocked.Exchange(ref disposed, 1);
                return new AgentProcessDetachState(hosted.Process.Handle, ProcessId, hosted.Process.Output.ConsumedOffset,
                    hosted.Process.Error.ConsumedOffset, InstanceId, PipeBytes);
            }
            return null;
        }
        finally
        {
            if (!released)
            {
                // 沒放開：照常是這個程序的主人。這段期間讀取剛好因為程序結束而停下的，補報結束
                Volatile.Write(ref detaching, 0);
                if (stdoutReader.IsCompleted)
                    _ = Task.Run(ReportExit);
            }
        }
    }

    /// <summary>
    /// 接回上一個 app 放開的程序（<see cref="DetachAsync"/> 的狀態）：實例代號沿用（核准卡的有效範圍認它），輸出從記下的位移接著讀。
    /// 同 Start：事件掛好後呼叫 BeginReading。接不回去丟 <see cref="AgentHostUnavailableException"/>
    /// </summary>
    /// <param name="replayFrom">
    /// 從這個 stdout 位移（會話的檢查點，要在放開時的位移之前、主機還留著）開始補送：到放開的位移為止是上一個 app 已經處理過的，
    /// 會話只拿來重建解析器的狀態（<see cref="StdoutOffset"/> 不超過 state.OutOffset 的行）。null＝從放開的位移接著讀
    /// </param>
    public static AgentProcess Attach(IAgentProcessHost host, AgentProcessDetachState state, long? replayFrom = null)
    {
        long from = replayFrom is { } requested && requested >= 0 && requested < state.OutOffset ? requested : state.OutOffset;
        var hosted = host.Attach(state with { OutOffset = from });
        var attached = new AgentProcess(new HostedBackend(hosted)) { ProcessId = hosted.ProcessId, InstanceId = state.InstanceId };
        Interlocked.Exchange(ref attached.pipeBytes, state.PipeBytes);
        if (from < state.OutOffset)
        {
            attached.replayUntil = state.OutOffset;
            hosted.HoldOutputFrom(from);   // 重播的那一段先留著：會話接好之後自己移動下限
        }
        return attached;
    }

    private void ReadStdout()
    {
        try
        {
            while (true)
            {
                var line = backend.Output.ReadLine();
                if (line == null)
                    break;
                if (replayUntil < 0 || StdoutOffset > replayUntil)
                    CountPipe(line);
                try
                {
                    LineReceived?.Invoke(this, line);
                }
                catch (Exception ex)
                {
                    Debug.WriteLine($"[AgentProcess] 處理輸出失敗：{ex}");
                }
            }
        }
        catch (Exception ex) when (ex is IOException or ObjectDisposedException or InvalidOperationException)
        {
            // 程序被結束時管線關閉
        }
        finally
        {
            // 沒預料到的例外（交給 PipeReadThread 記錄）也照樣回報結束：等著它的會話不會永遠等下去
            ReportExit();
        }
    }

    private void ReportExit()
    {
        // 放開的程序：讀取結束不是程序結束（它還在主機那裡跑）
        if (Volatile.Read(ref detaching) != 0 || Interlocked.Exchange(ref exitReported, 1) != 0)
            return;
        int? exitCode = backend.WaitForExit();

        exited.TrySetResult(exitCode);
        try
        {
            Exited?.Invoke(this, exitCode);
        }
        catch (Exception ex)
        {
            Debug.WriteLine($"[AgentProcess] 處理結束事件失敗：{ex}");
        }
    }

    private void ReadStderr()
    {
        try
        {
            while (true)
            {
                var line = backend.Error.ReadLine();
                if (line == null)
                    break;
                CountPipe(line);
                AppendStderr(line);
                try
                {
                    StderrReceived?.Invoke(this, line);
                }
                catch (Exception ex)
                {
                    Debug.WriteLine($"[AgentProcess] 處理錯誤輸出失敗：{ex}");
                }
            }
        }
        catch (Exception ex) when (ex is IOException or ObjectDisposedException or InvalidOperationException)
        {
        }
    }

    /// <summary>
    /// 把一行記進錯誤尾段：stderr 的每一行（ReadStderr），以及會話轉來的非 JSON stdout 行（CLI 偶爾把說明文字印在 stdout）。
    /// 注意 claude 續接失敗的「No conversation found…」印在 stderr，不在 stdout
    /// </summary>
    public void AppendStderr(string line)
    {
        if (string.IsNullOrWhiteSpace(line))
            return;
        lock (stderrTail)
        {
            stderrTail.Enqueue(AnsiPattern().Replace(line, string.Empty));
            while (stderrTail.Count > StderrTailLines)
                stderrTail.Dequeue();
        }
    }

    /// <param name="keep">只留這些行（整行判斷，在截長度之前：截過之後要認的字可能只剩一半）；null＝全部</param>
    public string GetStderrTail(int maxChars = 1500, Func<string, bool>? keep = null)
    {
        string[] lines;
        lock (stderrTail)
            lines = [.. stderrTail];
        return StderrTailOf(lines, maxChars, keep);
    }

    /// <summary><see cref="GetStderrTail"/> 的組法：先挑行、再從後面截成 <paramref name="maxChars"/> 字</summary>
    internal static string StderrTailOf(IEnumerable<string> lines, int maxChars, Func<string, bool>? keep)
    {
        var text = string.Join("\n", keep == null ? lines : lines.Where(keep));
        return text.Length <= maxChars ? text : "…" + text[^maxChars..];
    }

    /// <summary>寫一行到 stdin（多執行緒安全）；程序已結束丟 IOException</summary>
    public async Task WriteLineAsync(string line)
    {
        try
        {
            await writeLock.WaitAsync().ConfigureAwait(false);
        }
        catch (ObjectDisposedException ex)
        {
            // 程序剛結束、物件已釋放：呼叫端（WriteQuietlyAsync 等）只處理 IOException
            throw new IOException("代理程序已結束", ex);
        }
        try
        {
            if (HasExited || Volatile.Read(ref disposed) != 0)
                throw new IOException("代理程序已結束");
            await backend.WriteAsync(line + "\n").ConfigureAwait(false);
            CountPipe(line);
        }
        catch (Exception ex) when (ex is ObjectDisposedException or InvalidOperationException)
        {
            throw new IOException("代理程序已結束", ex);
        }
        finally
        {
            writeLock.Release();
        }
    }

    /// <summary>正常關閉：關 stdin 讓 CLI 收尾，逾時再結束整個程序樹</summary>
    public async Task CloseAsync(TimeSpan gracePeriod)
    {
        try
        {
            await writeLock.WaitAsync().ConfigureAwait(false);
            try
            {
                await backend.CloseInputAsync().ConfigureAwait(false);
            }
            finally
            {
                writeLock.Release();
            }
        }
        catch (Exception ex) when (ex is IOException or ObjectDisposedException or InvalidOperationException)
        {
        }

        var finished = await Task.WhenAny(exited.Task, Task.Delay(gracePeriod)).ConfigureAwait(false);
        if (finished != exited.Task)
            Kill();
    }

    public void Kill() => backend.Kill();

    /// <summary>擷取這個程序目前的程序樹（根＝這個程序）；要在結束程序之前取：根程序結束後，孫程序的父程序鏈就斷了</summary>
    public ProcessTreeSnapshot CaptureTree() => ProcessTreeSnapshot.Capture(ProcessId);

    /// <summary>
    /// 結束整個程序樹並確認都已結束（熱更新重開前「確認子孫都已結束」）：先擷取程序樹再 Kill，等樹上每個程序都結束（上限 timeout），
    /// 還有殘留就逐一結束、再等最多 2 秒。全部結束回 true。不 Dispose 這個物件（stdout 讀完、Exited 照常觸發）
    /// </summary>
    public async Task<bool> KillTreeAsync(TimeSpan timeout)
    {
        var tree = CaptureTree();
        Kill();
        if (await tree.WaitForExitAsync(timeout).ConfigureAwait(false))
            return true;
        tree.KillAlive();
        return await tree.WaitForExitAsync(TimeSpan.FromSeconds(2)).ConfigureAwait(false);
    }

    public void Dispose()
    {
        if (Interlocked.Exchange(ref disposed, 1) != 0)
            return;
        Kill();
        backend.Dispose();
        // writeLock 不 Dispose：寫入途中被釋放（程序結束、OnExited 釋放）時，那次寫入的 finally 還要 Release，
        // 釋放過的 SemaphoreSlim 會丟 ObjectDisposedException 蓋掉「代理程序已結束」的 IOException。沒用 AvailableWaitHandle 就沒有核心物件要釋放
    }

    [GeneratedRegex(@"\x1B\[[0-9;]*[A-Za-z]")]
    private static partial Regex AnsiPattern();

    // ───────────────────────────── 後端：直接開的程序／經代理主機 ─────────────────────────────

    /// <summary>程序的另一端：讀兩條輸出、寫 stdin、等結束、結束它。AgentProcess 其餘的行為（逐行回呼、錯誤尾段、關閉的寬限）兩種後端共用</summary>
    private interface IBackend : IDisposable
    {
        TextReader Output { get; }

        TextReader Error { get; }

        /// <summary>寫進 stdin 並送出（text 已含換行）；程序已結束丟 IOException、ObjectDisposedException 或 InvalidOperationException</summary>
        Task WriteAsync(string text);

        Task CloseInputAsync();

        /// <summary>等程序結束、回結束碼（不明回 null）。兩條輸出讀完之後才呼叫</summary>
        int? WaitForExit();

        /// <summary>結束整個程序樹（已結束就不做事）</summary>
        void Kill();
    }

    private sealed class LocalBackend : IBackend
    {
        private readonly Process process;

        public LocalBackend(Process process) => this.process = process;

        public TextReader Output => process.StandardOutput;

        public TextReader Error => process.StandardError;

        public async Task WriteAsync(string text)
        {
            // 同一個 writer 寫完再 flush：寫入途中被 Dispose 時，Process 會先把 StandardInput 清掉，再取一次會丟 InvalidOperationException
            var writer = process.StandardInput;
            await writer.WriteAsync(text).ConfigureAwait(false);
            await writer.FlushAsync().ConfigureAwait(false);
        }

        public Task CloseInputAsync()
        {
            process.StandardInput.Close();
            return Task.CompletedTask;
        }

        public int? WaitForExit()
        {
            try
            {
                process.WaitForExit();
                return process.ExitCode;
            }
            catch (Exception ex) when (ex is InvalidOperationException or Win32Exception)
            {
                return null;
            }
        }

        public void Kill()
        {
            try
            {
                if (!process.HasExited)
                    process.Kill(entireProcessTree: true);
            }
            catch (Exception ex) when (ex is InvalidOperationException or Win32Exception or NotSupportedException)
            {
            }
        }

        public void Dispose()
        {
            // 明確關掉三條管線（Process.Dispose 不會關，要等 GC 才釋放 handle）
            foreach (var close in new Action[] { () => process.StandardInput.Dispose(), () => process.StandardOutput.Dispose(), () => process.StandardError.Dispose() })
            {
                try
                {
                    close();
                }
                catch (Exception ex) when (ex is IOException or InvalidOperationException or ObjectDisposedException)
                {
                }
            }
            try
            {
                process.Dispose();
            }
            catch
            {
            }
        }
    }

    /// <summary>
    /// 經代理主機開的程序：輸出是主機轉來的位元組（以 UTF-8 解成行，同直接開時的 StandardOutputEncoding），stdin 以框送給主機。
    /// 結束程序由 app 自己照 PID 做（主機只搬位元組）：主機回報結束之前 PID 不會被重複使用（主機還握著那個程序）
    /// </summary>
    private sealed class HostedBackend : IBackend
    {
        private static readonly UTF8Encoding Utf8 = new(encoderShouldEmitUTF8Identifier: false);
        private readonly HostedProcess hosted;

        public HostedBackend(HostedProcess hosted) => this.hosted = hosted;

        public HostedProcess Process => hosted;

        public TextReader Output => hosted.Output;

        public TextReader Error => hosted.Error;

        public Task WriteAsync(string text) => hosted.WriteAsync(Utf8.GetBytes(text));

        public Task CloseInputAsync() => hosted.CloseInputAsync();

        public int? WaitForExit()
        {
            hosted.ExitTask.Wait();
            return hosted.ExitTask.Result;
        }

        public void Kill()
        {
            if (hosted.ExitTask.IsCompleted)
                return;
            try
            {
                using var process = System.Diagnostics.Process.GetProcessById(hosted.ProcessId);
                process.Kill(entireProcessTree: true);
            }
            catch (Exception ex) when (ex is ArgumentException or InvalidOperationException or Win32Exception or NotSupportedException)
            {
                // 已經結束
            }
        }

        public void Dispose()
        {
            // 讀行的執行緒不能卡在等資料上：程序已經被 Kill，主機稍後會回報結束；這裡先讓兩條串流讀到結尾
            hosted.Output.Complete();
            hosted.Error.Complete();
        }
    }
}

/// <summary>一個程序的身分：PID 會被重複使用，所以連建立時間（UTC 刻度）一起記；兩者都相同才是同一個程序</summary>
internal readonly record struct ProcessStamp(int Id, long StartTimeUtcTicks);

/// <summary>
/// 某個時間點的程序樹：根程序與它的所有子孫（依父程序 PID 串起；建立時間早於父程序的不算，避免父程序的 PID 被重複使用時認錯）。
/// 熱更新重開前用來確認舊程序的子孫（指令、MCP 伺服器、codex-command-runner…）都已結束：要在結束根程序之前擷取。
/// 不靠工作物件判斷：cmd 等一般程序開的孫程序不在 app 的工作物件裡（SILENT_BREAKAWAY_OK），但仍是這棵樹的一部分。
/// 擷取前中間的程序就已結束時，它的子孫接不上這棵樹（Windows 不會改掛父程序）——那種殘留要另外以 ChildProcessJob.GetProcessIds 檢查
/// </summary>
internal sealed partial class ProcessTreeSnapshot
{
    private static readonly TimeSpan PollInterval = TimeSpan.FromMilliseconds(50);

    private ProcessTreeSnapshot(IReadOnlyList<ProcessStamp> processes) => Processes = processes;

    public static ProcessTreeSnapshot Empty { get; } = new(Array.Empty<ProcessStamp>());

    /// <summary>樹上的程序：根在第一個，之後依層序；根已結束或打不開時為空</summary>
    public IReadOnlyList<ProcessStamp> Processes { get; }

    /// <summary>擷取以 rootProcessId 為根的程序樹（NtQuerySystemInformation 的程序表，不用 WMI）</summary>
    public static ProcessTreeSnapshot Capture(int rootProcessId)
    {
        if (TryGetStartTicks(rootProcessId) is not { } rootStart)
            return Empty;
        return new ProcessTreeSnapshot(FindDescendants(rootProcessId, rootStart, ReadProcessTable(), TryGetStartTicks));
    }

    /// <summary>
    /// 純函式：從程序表（PID、父程序 PID）找出根與它的子孫。startTicks 查不到的（已結束、沒有權限）不算；
    /// 建立時間早於父程序的不算（那是父程序 PID 被重複使用前就存在的別的程序）
    /// </summary>
    internal static List<ProcessStamp> FindDescendants(int rootId, long rootStartTicks, IReadOnlyList<(int Id, int ParentId)> table, Func<int, long?> startTicks)
    {
        var children = table.Where(p => p.Id != p.ParentId).ToLookup(p => p.ParentId, p => p.Id);
        var root = new ProcessStamp(rootId, rootStartTicks);
        var result = new List<ProcessStamp> { root };
        var seen = new HashSet<int> { rootId };
        var pending = new Queue<ProcessStamp>();
        pending.Enqueue(root);
        while (pending.Count > 0)
        {
            var parent = pending.Dequeue();
            foreach (var childId in children[parent.Id])
            {
                if (!seen.Add(childId) || startTicks(childId) is not { } start || start < parent.StartTimeUtcTicks)
                    continue;
                var child = new ProcessStamp(childId, start);
                result.Add(child);
                pending.Enqueue(child);
            }
        }
        return result;
    }

    /// <summary>還活著的（同一個 PID、建立時間相同、還沒結束）</summary>
    public IReadOnlyList<ProcessStamp> GetAlive() => Processes.Where(p => TryGetStartTicks(p.Id) == p.StartTimeUtcTicks).ToList();

    /// <summary>等樹上的程序都結束；timeout 內都結束回 true</summary>
    public async Task<bool> WaitForExitAsync(TimeSpan timeout, CancellationToken cancellationToken = default)
    {
        var started = Stopwatch.GetTimestamp();
        while (true)
        {
            if (GetAlive().Count == 0)
                return true;
            if (Stopwatch.GetElapsedTime(started) >= timeout)
                return false;
            await Task.Delay(PollInterval, cancellationToken).ConfigureAwait(false);
        }
    }

    /// <summary>逐一結束樹上還活著的程序（不再依父子關係），回傳結束了幾個</summary>
    public int KillAlive()
    {
        int killed = 0;
        foreach (var stamp in Processes)
        {
            try
            {
                using var process = Process.GetProcessById(stamp.Id);
                if (process.HasExited || process.StartTime.ToUniversalTime().Ticks != stamp.StartTimeUtcTicks)
                    continue;
                process.Kill();
                killed++;
            }
            catch (Exception ex) when (ex is ArgumentException or InvalidOperationException or Win32Exception or NotSupportedException)
            {
                // 已經結束或沒有權限
            }
        }
        return killed;
    }

    /// <summary>程序的建立時間（UTC 刻度）；已結束、不存在或打不開回 null</summary>
    private static long? TryGetStartTicks(int processId)
    {
        if (processId <= 0)
            return null;
        try
        {
            using var process = Process.GetProcessById(processId);
            return process.HasExited ? null : process.StartTime.ToUniversalTime().Ticks;
        }
        catch (Exception ex) when (ex is ArgumentException or InvalidOperationException or Win32Exception or NotSupportedException)
        {
            return null;
        }
    }
}
