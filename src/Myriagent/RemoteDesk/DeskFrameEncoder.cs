using Myriagent.Remote;

namespace Myriagent.RemoteDesk;

/// <summary>
/// 遠端桌面的影格編碼：差異在 Protocol 的 <see cref="DeskFrameDiff"/>，這裡只把一塊壓成 JPEG。
/// 壓成 JPEG 那一步各平台自己做：Windows 是 GDI+（DeskFrameEncoder.Win.cs）、macOS 是 ImageIO（src/Myriagent.Mac/RemoteDesk/）。只在擷取執行緒用（GDI+ 的物件不跨執行緒）
/// </summary>
internal sealed partial class DeskFrameEncoder : IDeskJpeg
{
    public static readonly DeskFrameEncoder Instance = new();

    /// <summary>變動的格子（<see cref="DeskFrameDiff.ChangedTiles"/>）</summary>
    public static bool[] ChangedTiles(byte[]? previous, byte[] current, int width, int height, bool key, out int cols, out int rows)
        => DeskFrameDiff.ChangedTiles(previous, current, width, height, key, out cols, out rows);

    /// <summary>這一張要送的區塊（沒有變動回空的）</summary>
    public IReadOnlyList<DeskTile> Encode(byte[]? previous, byte[] current, int width, int height, int quality, bool key)
        => DeskFrameDiff.Encode(previous, current, width, height, quality, key, this);

    byte[] IDeskJpeg.Encode(byte[] bgra, int width, DeskRect rect, int quality) => Jpeg(bgra, width, rect, quality);
}
