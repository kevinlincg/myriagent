// swiftc -D CLIPBOARD_TESTS macos/main.swift tools/macos/ClipboardTests.swift -o /tmp/myriagent-clipboard-tests
// 只使用具名測試剪貼簿與隱藏的 WKWebView，不碰一般剪貼簿、不啟動 agent。
import AppKit
import WebKit
import ImageIO

func check(_ condition: @autoclosure () -> Bool, _ message: String) {
    if !condition() { fatalError(message) }
}
func until(_ done: () -> Bool) {
    let deadline = Date().addingTimeInterval(10)
    while !done() && Date() < deadline { RunLoop.main.run(until: Date().addingTimeInterval(0.01)) }
    check(done(), "等待 WebKit 逾時")
}
func js(_ view: WKWebView, _ script: String) -> Any? {
    var done = false
    var value: Any?
    var failure: Error?
    view.evaluateJavaScript(script) { result, error in value = result; failure = error; done = true }
    until { done }
    check(failure == nil, "JavaScript 失敗：\(String(describing: failure))")
    return value
}

struct ClipboardTests {
    static func run() throws {
        _ = NSApplication.shared
        let board = NSPasteboard(name: NSPasteboard.Name("myriagent-test-" + UUID().uuidString))
        defer { board.releaseGlobally() }
        let rep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: 2, pixelsHigh: 2, bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)!
        rep.bitmapData?.initialize(repeating: 255, count: rep.bytesPerRow * rep.pixelsHigh)
        let png = rep.representation(using: .png, properties: [:])!
        let tiff = rep.representation(using: .tiff, properties: [:])!
        board.clearContents(); board.setData(png, forType: .png)
        check(clipboardScreenshotPNG(board) == png, "PNG 必須原樣保留")
        board.clearContents(); board.setData(tiff, forType: .tiff)
        let converted = clipboardScreenshotPNG(board)
        check(converted != nil && converted!.starts(with: [137, 80, 78, 71]), "TIFF 應轉成 PNG")
        board.setString("文字優先", forType: .string)
        check(clipboardScreenshotPNG(board) == nil, "圖片加文字不應攔截文字貼上")
        board.clearContents(); board.setData(png, forType: .png); board.setString("file:///tmp/example.png", forType: .fileURL)
        check(clipboardScreenshotPNG(board) == nil, "Finder 檔案拷貝應留給檔案路徑")
        board.clearContents(); board.setData(Data("broken".utf8), forType: .tiff)
        check(clipboardScreenshotPNG(board) == nil, "損壞圖片應拒絕")

        if let url = isolatedShellURL() {
            try fullPage(url: url, board: board, png: png, tiff: tiff)
            return
        }

        let controller = WindowController(url: URL(string: "about:blank")!)
        var rules = try String(contentsOfFile: "web/clipboardrules.js", encoding: .utf8)
        rules = rules.replacingOccurrences(of: "export ", with: "")
        controller.webView.loadHTMLString("<textarea id='input'></textarea><textarea id='other'></textarea><script>\(rules)\nwindow.received=[];registerClipboardTarget(document.querySelector('#input'), f=>window.received.push({name:f.name,type:f.type,size:f.size}));window.fixtureReady=true;</script>", baseURL: URL(string: "about:blank"))
        var ready = false
        let deadline = Date().addingTimeInterval(10)
        while !ready && Date() < deadline {
            RunLoop.main.run(until: Date().addingTimeInterval(0.05))
            ready = (js(controller.webView, "window.fixtureReady === true") as? Bool) == true
        }
        check(ready, "剪貼簿測試頁沒載入")
        _ = js(controller.webView, "document.querySelector('#input').focus()")
        for (type, data) in [(NSPasteboard.PasteboardType.png, png), (.tiff, tiff)] {
            board.clearContents(); board.setData(data, forType: type)
            var done = false
            var handled = false
            controller.pasteScreenshot(from: board) { handled = $0; done = true }
            until { done }
            check(handled, "原生圖片未送達")
        }
        check((js(controller.webView, "window.received.length") as? Int) == 2, "PNG 與 TIFF 都應到達輸入區")
        check((js(controller.webView, "window.received.every(f=>f.type==='image/png' && f.size>0)") as? Bool) == true, "收到的圖片格式不對")
        _ = js(controller.webView, "document.querySelector('#other').focus()")
        var done = false
        var handled = true
        controller.pasteScreenshot(from: board) { handled = $0; done = true }
        until { done }
        check((js(controller.webView, "window.received.length") as? Int) == 2, "圖片不能貼到非對話輸入框")
        _ = js(controller.webView, "document.querySelector('#input').focus()")
        board.setString("一般文字", forType: .string)
        done = false
        controller.pasteScreenshot(from: board) { handled = $0; done = true }
        until { done }
        check(!handled, "有文字時必須交回一般貼上")
        print("PNG、TIFF、文字、檔案與聚焦輸入框的原生→WebKit 貼圖測試通過")
    }

    static func fullPage(url: URL, board: NSPasteboard, png: Data, tiff: Data) throws {
        let controller = WindowController(url: url)
        until { (js(controller.webView, "!!document.querySelector('.cinput') && typeof window.myriagentBeginClipboardPaste === 'function'") as? Bool) == true }
        _ = js(controller.webView, "document.querySelector('.cinput').focus()")
        for (index, fixture) in [(NSPasteboard.PasteboardType.png, png), (.tiff, tiff)].enumerated() {
            board.clearContents(); board.setData(fixture.1, forType: fixture.0)
            var done = false
            var handled = false
            controller.pasteScreenshot(from: board) { handled = $0; done = true }
            until { done }
            check(handled, "完整頁面的原生貼圖沒有送達")
            until { (js(controller.webView, "document.querySelectorAll('.in-composer .chip-att').length >= \(index + 1)") as? Bool) == true }
        }
        until { (js(controller.webView, "Array.from(document.querySelectorAll('.in-composer .att-img img')).length===2 && Array.from(document.querySelectorAll('.in-composer .att-img img')).every(i=>i.complete && i.naturalWidth>0)") as? Bool) == true }
        // 實際 HTML 選檔 change → File/FormData → Go 附件，補驗原生貼圖之外的本機上傳路徑。
        let encodedPNG = png.base64EncodedString()
        let picked = js(controller.webView, "(()=>{const input=document.querySelector('input[data-field=attachInput]');const data=new DataTransfer();data.items.add(new File([Uint8Array.from(atob('\(encodedPNG)'),c=>c.charCodeAt(0))],'選取的圖片.png',{type:'image/png'}));data.items.add(new File(['upload smoke'],'文件.txt',{type:'text/plain'}));input.files=data.files;input.dispatchEvent(new Event('change',{bubbles:true}));return true})()") as? Bool
        check(picked == true, "無法送出 HTML 選檔事件")
        until { (js(controller.webView, "document.querySelectorAll('.in-composer .chip-att').length===4 && Array.from(document.querySelectorAll('.in-composer .att-img img')).length===3 && Array.from(document.querySelectorAll('.in-composer .att-img img')).every(i=>i.complete && i.naturalWidth>0)") as? Bool) == true }
        if let path = ProcessInfo.processInfo.environment["MYRIAGENT_CLIPBOARD_SMOKE_SNAPSHOT"] {
            var done = false
            var failure: Error?
            controller.webView.takeSnapshot(with: nil) { image, error in
                failure = error
                if let tiff = image?.tiffRepresentation, let rep = NSBitmapImageRep(data: tiff), let data = rep.representation(using: .png, properties: [:]) {
                    do { try data.write(to: URL(fileURLWithPath: path)) } catch { failure = error }
                } else if error == nil { failure = NSError(domain: "ClipboardTests", code: 1, userInfo: [NSLocalizedDescriptionKey: "無法產生快照"]) }
                done = true
            }
            until { done }
            if let failure { throw failure }
        }
        let result = js(controller.webView, "JSON.stringify({title:document.title,attachments:document.querySelectorAll('.in-composer .chip-att').length,images:Array.from(document.querySelectorAll('.in-composer .att-img img')).map(i=>({loaded:i.complete,width:i.naturalWidth}))})") as? String ?? "{}"
        if let path = ProcessInfo.processInfo.environment["MYRIAGENT_CLIPBOARD_SMOKE_RESULT"] { try result.write(toFile: path, atomically: true, encoding: .utf8) }
        print("完整Go頁面的原生PNG/TIFF→Composer→附件晶片與縮圖通過：" + result)
    }

}
