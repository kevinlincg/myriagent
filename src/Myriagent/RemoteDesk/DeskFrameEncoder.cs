using System.Drawing;
using System.Drawing.Imaging;
using System.Runtime.InteropServices;
using Myriagent.Remote;

namespace Myriagent.RemoteDesk;

/// <summary>
/// 遠端桌面的影格編碼（桌面這一份，GDI+）：差異在 Protocol 的 <see cref="DeskFrameDiff"/>，這裡只把一塊壓成 JPEG。只在擷取執行緒用（GDI+ 的物件不跨執行緒）
/// </summary>
internal sealed class DeskFrameEncoder : IDeskJpeg
{
    public static readonly DeskFrameEncoder Instance = new();

    private static readonly ImageCodecInfo JpegCodec = ImageCodecInfo.GetImageEncoders().First(c => c.FormatID == ImageFormat.Jpeg.Guid);

    /// <summary>變動的格子（<see cref="DeskFrameDiff.ChangedTiles"/>）</summary>
    public static bool[] ChangedTiles(byte[]? previous, byte[] current, int width, int height, bool key, out int cols, out int rows)
        => DeskFrameDiff.ChangedTiles(previous, current, width, height, key, out cols, out rows);

    /// <summary>這一張要送的區塊（沒有變動回空的）</summary>
    public IReadOnlyList<DeskTile> Encode(byte[]? previous, byte[] current, int width, int height, int quality, bool key)
        => DeskFrameDiff.Encode(previous, current, width, height, quality, key, this);

    byte[] IDeskJpeg.Encode(byte[] bgra, int width, DeskRect rect, int quality) => Jpeg(bgra, width, rect, quality);

    /// <summary>緩衝裡的一塊壓成 JPEG</summary>
    public static byte[] Jpeg(byte[] bgra, int width, DeskRect rect, int quality)
    {
        using var bitmap = new Bitmap(rect.W, rect.H, PixelFormat.Format32bppRgb);
        var data = bitmap.LockBits(new Rectangle(0, 0, rect.W, rect.H), ImageLockMode.WriteOnly, PixelFormat.Format32bppRgb);
        try
        {
            var stride = width * 4;
            for (var y = 0; y < rect.H; y++)
                Marshal.Copy(bgra, (rect.Y + y) * stride + rect.X * 4, data.Scan0 + y * data.Stride, rect.W * 4);
        }
        finally
        {
            bitmap.UnlockBits(data);
        }

        using var parameters = new EncoderParameters(1);
        parameters.Param[0] = new EncoderParameter(Encoder.Quality, (long)Math.Clamp(quality, 10, 95));
        using var stream = new MemoryStream();
        bitmap.Save(stream, JpegCodec, parameters);
        return stream.ToArray();
    }
}
