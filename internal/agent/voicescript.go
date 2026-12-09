package agent

// 辨識程序的腳本（C# 的 WhisperVoiceTranscriber.Script；寫到工作資料夾執行）。stdout 只寫一行一個 JSON；記錄寫 stderr。
// 與 C# 版的差別只有拿掉 Windows 專用的 creationflags（不開主控台視窗；macOS／Linux 的 subprocess 不認得它）。
// 內容改了就換 voiceScriptFileName 的名字，舊的留著不影響。
const voiceScriptFileName = "whisper_worker_v1.py"

const voiceWorkerScript = `# Clode Myriagent 語音訊息的本機辨識程序（faster-whisper）。由 app 啟動，不要直接執行：
# stdin 每行一個請求 {"id": n, "path": "錄音檔"}，stdout 每行一個結果 {"id", "ok", "text", "duration"} 或 {"id", "ok": false, "error"}；
# 一開始先回 {"event": "ready", "device", "model"}（或 {"event": "fatal", "error"} 後結束）。stdin 關閉就結束。
import argparse
import json
import subprocess
import sys

PROMPT = '以下是臺灣繁體中文的語音指令。'


def emit(obj):
    sys.stdout.write(json.dumps(obj, ensure_ascii=False) + '\n')
    sys.stdout.flush()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('--ffmpeg', required=True)
    ap.add_argument('--gpu-model', default='large-v3')
    ap.add_argument('--cpu-model', default='small')
    ap.add_argument('--cpu-only', action='store_true')
    args = ap.parse_args()
    try:
        import numpy as np
        from faster_whisper import WhisperModel
    except Exception as e:
        emit({'event': 'fatal', 'error': 'faster-whisper 沒有安裝：' + repr(e)})
        return 2

    choices = [('cpu', 'int8', args.cpu_model)] if args.cpu_only else [('cuda', 'float16', args.gpu_model), ('cpu', 'int8', args.cpu_model)]
    model = None
    used = None
    errors = []
    for device, compute, name in choices:
        try:
            candidate = WhisperModel(name, device=device, compute_type=compute)
            # 先辨識一秒的靜音：顯示卡的程式庫缺了的話在這裡就會失敗，改用下一個
            segments, _ = candidate.transcribe(np.zeros(16000, dtype=np.float32), language='zh', beam_size=1)
            list(segments)
            model = candidate
            used = (device, name)
            break
        except Exception as e:
            errors.append(device + ': ' + repr(e)[:300])
            print('load failed: ' + device + ' ' + repr(e), file=sys.stderr, flush=True)
    if model is None:
        emit({'event': 'fatal', 'error': '載入語音辨識模型失敗：' + ' / '.join(errors)})
        return 2
    emit({'event': 'ready', 'device': used[0], 'model': used[1]})

    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            request = json.loads(line)
            rid = request['id']
            path = request['path']
        except Exception:
            continue
        try:
            decoded = subprocess.run(
                [args.ffmpeg, '-nostdin', '-loglevel', 'error', '-i', path, '-f', 'f32le', '-ac', '1', '-ar', '16000', '-'],
                stdin=subprocess.DEVNULL, capture_output=True, timeout=300)
            if decoded.returncode != 0:
                raise RuntimeError('ffmpeg 讀不了錄音檔：' + decoded.stderr.decode('utf-8', 'replace').strip()[-300:])
            audio = np.frombuffer(decoded.stdout, dtype=np.float32)
            text = ''
            if len(audio) > 0:
                segments, _ = model.transcribe(audio, language='zh', initial_prompt=PROMPT, vad_filter=True, beam_size=1,
                                               condition_on_previous_text=False)
                text = ''.join(s.text for s in segments)
            emit({'id': rid, 'ok': True, 'text': text, 'duration': len(audio) / 16000.0})
        except Exception as e:
            emit({'id': rid, 'ok': False, 'error': repr(e)[:500]})
    return 0


if __name__ == '__main__':
    sys.exit(main())
`
