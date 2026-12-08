// In-memory design preview. Compiled only for the simulator; never pairs a host.
#if targetEnvironment(simulator)
import SwiftUI
import WebKit

enum SimulatorWorkspacePreview {
    final class Preview: NSObject, WKURLSchemeHandler, WKNavigationDelegate {
        func webView(_ webView: WKWebView, start urlSchemeTask: WKURLSchemeTask) {
            guard let url = urlSchemeTask.request.url,
                  let root = Bundle.main.url(forResource: "mobile-ui", withExtension: nil) else {return}
            let file = root.appendingPathComponent(url.path == "/" ? "mobile.html" : String(url.path.dropFirst())).standardizedFileURL
            guard file.path.hasPrefix(root.path + "/"), let data = try? Data(contentsOf: file) else {
                urlSchemeTask.didFailWithError(URLError(.fileDoesNotExist)); return
            }
            let types = ["html": "text/html", "js": "text/javascript", "css": "text/css", "png": "image/png"]
            urlSchemeTask.didReceive(URLResponse(url: url, mimeType: types[file.pathExtension] ?? "application/octet-stream",
                                                 expectedContentLength: data.count, textEncodingName: "utf-8"))
            urlSchemeTask.didReceive(data); urlSchemeTask.didFinish()
        }
        func webView(_ webView: WKWebView, stop urlSchemeTask: WKURLSchemeTask) {}
        func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction,
                     decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
            decisionHandler(action.request.url?.scheme == "cage-preview" ? .allow : .cancel)
        }
    }
    static func makeWebView(model: ConnectionModel, id: String) -> (web: WKWebView, delegate: Preview) {
        let delegate = Preview()
        let origin = URL(string: "cage-preview://app/")!
        let config = WKWebViewConfiguration()
        config.websiteDataStore = .nonPersistent()
        config.applicationNameForUserAgent = "CageMobile/1 CageLocale/ru"
        config.setURLSchemeHandler(delegate, forURLScheme: "cage-preview")
        config.userContentController.add(DeviceWebBridge(model: model, id: id, origin: origin), name: "cageDevices")
        config.userContentController.addUserScript(WKUserScript(source: fixture, injectionTime: .atDocumentStart, forMainFrameOnly: true))
        let view = WKWebView(frame: .zero, configuration: config)
        view.scrollView.contentInsetAdjustmentBehavior = .never
        view.navigationDelegate = delegate
        view.load(URLRequest(url: origin))
        return (view, delegate)
    }

    static let fixture = #"""
    (() => {
      const projects = [{name: "Cage", path: "/示例项目/cage"}, {name: "Личный сайт", path: "/示例项目/website"}];
      let sequence = 0;
      const uuid = () => "preview-" + (++sequence);
      if (!crypto.randomUUID) crypto.randomUUID = uuid;
      const snapshot = (id, workspace, title, turns = []) => ({id, workspace, title, turns,
        revision: 1, generation: "simulator-preview", updated_at: new Date().toISOString()});
      const sessions = [
        snapshot("preview-ui", projects[0].path, "Проверка мобильного интерфейса", [{id: "turn-ui", prompt: "Проверь мобильную вёрстку и боковую панель.",
          text: "В этой демонстрационной сессии можно посмотреть оформление сообщений, поле ввода и переключение между проектами.\n\nМожно также создать сессию и отправить пробное сообщение.", status: "completed"}]),
        snapshot("preview-approval", projects[0].path, "Пример подтверждения инструмента", [{id: "turn-approval", prompt: "Посмотри каталог проекта.", text: "Нужно подтвердить следующий вызов инструмента.",
          status: "running", approval: {id: "approval-demo", tool: "Bash", input: {command: "ls -la", description: "Просмотреть файлы демонстрационного проекта"}}}]),
        snapshot("preview-website", projects[1].path, "Настройка оформления главной страницы", [{id: "turn-website", prompt: "Посмотри отступы у заголовка главной страницы.",
          text: "Это демонстрационная сессия второго проекта.", status: "completed"}])
      ];
      window.fetch = async (input, options = {}) => {
        const url = new URL(typeof input === "string" ? input : input.url, location.href);
        const path = url.pathname.replace("/api/mobile/cli", "");
        const body = options.body ? JSON.parse(options.body) : null;
        let value;
        if (path === "/projects") value = {host: window.__cageDevices?.devices.find(d => d.id === window.__cageDevices.current)?.name || "Предпросмотр в симуляторе", ready: true, projects};
        else if (path === "/sessions" && !body) value = {sessions};
        else if (path === "/sessions") {
          value = snapshot(uuid(), body.workspace, "Новая сессия"); sessions.unshift(value);
        } else {
          const [, , id, action] = path.split("/");
          value = sessions.find(s => s.id === id);
          if (!value) return new Response("Демонстрационная сессия не найдена.", {status: 404, headers: {"Content-Type": "text/plain"}});
          if (action === "metadata") {
            if (body.title !== undefined) value.title = value.custom_title = body.title;
            if (body.pinned !== undefined) value.pinned = body.pinned;
            value.metadata_set = true;
          } else if (action === "delete") {
            sessions.splice(sessions.indexOf(value), 1);
            return new Response(JSON.stringify({ok: true}), {headers: {"Content-Type": "application/json"}});
          } else if (action === "messages") {
            if (!value.custom_title) value.title = body.text.slice(0, 30);
            value.turns.push({id: body.request_id, prompt: body.text, status: "completed",
              text: "Демонстрационное сообщение получено. Это предпросмотр без подключения к компьютеру и вызова модели."});
          } else if (action === "approval") {
            const turn = value.turns.at(-1);
            turn.status = "completed"; delete turn.approval;
            turn.text = body.allow ? "Демонстрационный запрос одобрен. Команда не будет выполнена." : "Демонстрационный запрос отклонён.";
          } else if (action === "stop") value.turns.at(-1).status = "stopped";
          if (body) {value.revision++; value.updated_at = new Date().toISOString();}
        }
        return new Response(JSON.stringify(value), {headers: {"Content-Type": "application/json"}});
      };
    })();
    """#
}
#endif
