import Cocoa
import Darwin

@main
final class CageUpdateInstaller: NSObject, NSApplicationDelegate {
    private var plan: CageUpdatePlan!
    private var manager = FileManager.default
    private var committed = false
    private var didReplace = false
    private var originalVersion = ""
    private var installLocks: [CageUpdateLock] = []

    static func main() {
        CageProfile.pinEnvironment()
        let app = NSApplication.shared
        let delegate = CageUpdateInstaller(); app.delegate = delegate
        app.setActivationPolicy(.accessory)
        withExtendedLifetime(delegate) { app.run() }
    }
    func applicationDidFinishLaunching(_ notification: Notification) {
        DispatchQueue.global(qos: .userInitiated).async {
            do {
                try self.readPlan()
                let directory = URL(fileURLWithPath: self.plan.target).deletingLastPathComponent()
                DispatchQueue.main.async {
                    if FileManager.default.isWritableFile(atPath: directory.path) &&
                       FileManager.default.isWritableFile(atPath: self.plan.target) { self.prepare() }
                    else {
                        NSWorkspace.shared.requestAuthorization(to: .replaceFile) { authorization, _ in
                            DispatchQueue.main.async {
                                guard let authorization else { self.finishBeforeCommit("Нет разрешения на установку. Прежняя версия сохранена."); return }
                                self.manager = FileManager(authorization: authorization)
                                self.prepare()
                            }
                        }
                    }
                }
            } catch { self.finishBeforeCommit(error.localizedDescription) }
        }
    }
    private func readPlan() throws {
        guard CommandLine.arguments.count == 2 else { throw CageUpdateError("Недопустимое задание на установку.") }
        let location = URL(fileURLWithPath: CommandLine.arguments[1]).resolvingSymlinksInPath()
        let directory = location.deletingLastPathComponent()
        let attributes = try FileManager.default.attributesOfItem(atPath: directory.path)
        guard (attributes[.ownerAccountID] as? NSNumber)?.uint32Value == getuid(),
              ((attributes[.posixPermissions] as? NSNumber)?.intValue ?? 0) & 0o077 == 0 else { throw CageUpdateError("Недопустимые права доступа к каталогу установки.") }
        let data = try Data(contentsOf: location)
        guard data.count <= 16384 else { throw CageUpdateError("Задание на установку слишком велико.") }
        plan = try JSONDecoder().decode(CageUpdatePlan.self, from: data)
        guard CageUpdateProcess.isNativeParent(plan.parentPID, target: URL(fileURLWithPath: plan.target)) else { throw CageUpdateError("Задание на установку относится к другому экземпляру Cage.") }
        let selfURL = URL(fileURLWithPath: CommandLine.arguments[0]).resolvingSymlinksInPath()
        let expectedTeam: String
        if plan.unsignedSource {
            guard plan.team == cageOfficialAppleTeamID else { throw CageUpdateError("Издатель задания на установку не совпадает с ожидаемым.") }
            expectedTeam = cageOfficialAppleTeamID
        } else {
            let ownTeam = try CageUpdateFiles.signingInfo(selfURL, bundle: false, currentApp: true)
            guard ownTeam == plan.team else { throw CageUpdateError("Путь или подпись задания на установку не совпадают с ожидаемыми.") }
            expectedTeam = ownTeam
        }
        guard URL(fileURLWithPath: plan.candidate).resolvingSymlinksInPath().path == directory.appendingPathComponent("Cage.app").path,
              plan.backup == directory.appendingPathComponent("previous.app").path,
              plan.resultPath == directory.deletingLastPathComponent().appendingPathComponent("last-result.json").path,
              selfURL.deletingLastPathComponent() == directory else { throw CageUpdateError("Путь или подпись задания на установку не совпадают с ожидаемыми.") }
        let target = URL(fileURLWithPath: plan.target)
        guard target == target.resolvingSymlinksInPath(), target.pathExtension == "app", !target.path.hasPrefix("/Volumes/") else { throw CageUpdateError("Этот каталог установки не поддерживает автоматическое обновление.") }
        if plan.unsignedSource {
            guard CageUpdateFiles.isInstalledApplicationsPath(target) else { throw CageUpdateError("В этом каталоге нельзя автоматически перейти на официально подписанную версию.") }
            try CageUpdateFiles.verifyUnsignedAppIdentity(target)
        } else {
            _ = try CageUpdateFiles.signingInfo(target, bundle: true, expectedTeam: expectedTeam, currentApp: true)
        }
        try verifyCandidate(URL(fileURLWithPath: plan.candidate))
        let info = try PropertyListSerialization.propertyList(from: Data(contentsOf: target.appendingPathComponent("Contents/Info.plist")), format: nil) as? [String: Any]
        guard let current = info?["CageVersion"] as? String, CageUpdateVersion.isNewer(plan.version, than: current) else { throw CageUpdateError("Версия обновления должна быть новее установленной.") }
        originalVersion = current
        installLocks = [try CageUpdateLock.installer(for: target), try CageUpdateLock.installer(for: URL(fileURLWithPath: plan.candidate)),
                        try CageUpdateLock.profile(directory.deletingLastPathComponent(), installing: true)]
    }
    private func prepare() {
        DispatchQueue.global(qos: .userInitiated).async {
            do {
                let backup = URL(fileURLWithPath: self.plan.backup)
                if FileManager.default.fileExists(atPath: backup.path) { try FileManager.default.removeItem(at: backup) }
                try FileManager.default.copyItem(at: URL(fileURLWithPath: self.plan.target), to: backup)
                if self.plan.unsignedSource {
                    try CageUpdateFiles.verifyUnsignedAppIdentity(backup, version: self.originalVersion)
                } else {
                    _ = try CageUpdateFiles.signingInfo(backup, bundle: true, expectedTeam: self.plan.team, currentApp: true)
                }
                self.send(["status": "ready", "canConfirmCommit": true])
                let command = FileHandle.standardInput.readDataToEndOfFile()
                guard command == Data("COMMIT\n".utf8) else { self.exitHelper(); return }
                self.committed = true
                if self.plan.requiresCommitReceipt { self.send(["status": "committed"]) }
                // NSRunningApplication.isTerminated does not refresh reliably in
                // an accessory helper without KVO; reparenting is kernel-atomic.
                guard CageUpdateFiles.waitForParentExit(self.plan.parentPID, timeout: 90) else { throw CageUpdateError("Cage ещё работает. Обновление не установлено.") }
                let target = URL(fileURLWithPath: self.plan.target)
                let windows: CageUpdateLock
                do { windows = try CageUpdateLock(directory: target) }
                catch { self.record(success: false, message: error.localizedDescription); self.exitHelper(); return }
                if CageUpdateProcess.hasOtherWindow(target) {
                    self.record(success: false, message: "Другое окно Cage ещё работает. Прежняя версия сохранена. Закройте Cage и повторите обновление.")
                    self.exitHelper(); return
                }
                try withExtendedLifetime(windows) { try self.replace() }
                DispatchQueue.main.async { self.openInstalled() }
            } catch {
                let parentGone = self.plan != nil && CageUpdateFiles.parentHasExited(self.plan.parentPID)
                if self.didReplace || (self.committed && parentGone) {
                    self.recover(error.localizedDescription)
                } else if self.committed {
                    // The original App is still running and nothing was
                    // replaced. Reopening it here would start a second instance.
                    self.record(success: false, message: error.localizedDescription + ". Прежняя версия сохранена.")
                    self.exitHelper()
                } else {
                    self.finishBeforeCommit(error.localizedDescription)
                }
            }
        }
    }
    private func replace() throws {
        let target = URL(fileURLWithPath: plan.target)
        let candidate = URL(fileURLWithPath: plan.candidate)
        if plan.unsignedSource {
            try CageUpdateFiles.verifyUnsignedAppIdentity(target, version: originalVersion)
        } else {
            _ = try CageUpdateFiles.signingInfo(target, bundle: true, expectedTeam: plan.team, currentApp: true)
        }
        try verifyCandidate(candidate)
        try CageUpdateFiles.replaceAndVerify(target: target, candidate: candidate, backup: URL(fileURLWithPath: plan.backup), manager: manager, onReplace: { self.didReplace = true }, restoreOriginal: { try self.restoreOriginal() }) {
            try self.verifyCandidate($0)
        }
    }
    private func verifyCandidate(_ url: URL) throws {
        do { try CageUpdateFiles.verifyApp(url, version: plan.version, team: plan.team) }
        catch { discardCLIArchive(); throw error }
    }
    private func discardCLIArchive() {
        guard plan.requiresCommitReceipt else { return }
        let root = CageProfile.configURL().deletingLastPathComponent().appendingPathComponent("updates")
        guard root.resolvingSymlinksInPath().path == URL(fileURLWithPath: plan.resultPath).deletingLastPathComponent().resolvingSymlinksInPath().path else { return }
        CageUpdateFiles.discardCachedArchive(in: root)
    }
    private func restoreOriginal() throws {
        try CageUpdateFiles.restore(backup: URL(fileURLWithPath: plan.backup), target: URL(fileURLWithPath: plan.target), manager: manager) {
            self.installLocks.append(try CageUpdateLock.installer(for: $0))
        }
    }
    private func openInstalled() {
        let configuration = NSWorkspace.OpenConfiguration()
        configuration.activates = true
        configuration.createsNewApplicationInstance = true
        let token = UUID().uuidString
        var environment = CageProfile.relaunchEnvironment(); environment["CAGE_UPDATE_CONFIRMATION"] = token
        configuration.environment = environment
        NSWorkspace.shared.openApplication(at: URL(fileURLWithPath: plan.target), configuration: configuration) { app, error in
            guard error == nil, let app else { self.recover("Не удалось запустить новую версию. Восстанавливается прежняя версия."); return }
            guard CageUpdateProcess.executable(app.processIdentifier)?.path == URL(fileURLWithPath: self.plan.target).appendingPathComponent("Contents/MacOS/Cage").path else {
                self.recover("Новая версия запустилась из другого каталога. Восстанавливается прежняя версия."); return
            }
            let monitor = CageUpdateProcessMonitor(pid: app.processIdentifier)
            let acknowledgement = URL(fileURLWithPath: self.plan.resultPath).deletingLastPathComponent().appendingPathComponent("launch-\(token).json")
            DispatchQueue.global(qos: .utility).async {
                let deadline = Date().addingTimeInterval(90)
                while !monitor.hasExited && Date() < deadline {
                    if let data = try? Data(contentsOf: acknowledgement), data.count < 1024,
                       let value = try? JSONSerialization.jsonObject(with: data) as? [String: String], value["version"] == self.plan.version {
                        try? FileManager.default.removeItem(at: acknowledgement)
                        self.record(success: true, message: "Cage обновлён до версии \(self.plan.version)")
                        self.cleanSuccessfulTask(); self.exitHelper(); return
                    }
                    Thread.sleep(forTimeInterval: 0.2)
                }
                DispatchQueue.main.async { _ = app.terminate() }
                if monitor.waitForExit(timeout: 10) { self.recover("Рабочее пространство новой версии не открылось. Восстанавливается прежняя версия.") }
                else {
                    self.record(success: false, message: "Готовность новой версии не подтверждена. Закройте Cage и повторите попытку. Резервная копия прежней версии сохранена.")
                    self.exitHelper()
                }
            }
        }
    }
    private func recover(_ reason: String) {
        DispatchQueue.global(qos: .userInitiated).async {
            var message = reason
            var canOpen = false
            let target = URL(fileURLWithPath: self.plan.target), backup = URL(fileURLWithPath: self.plan.backup)
            do {
                let originalIntact = (try? CageUpdateFiles.verifyInstalledOriginal(target, version: self.originalVersion, team: self.plan.team, unsignedSource: self.plan.unsignedSource)) != nil
                if self.didReplace || !originalIntact {
                    try CageUpdateFiles.verifyInstalledOriginal(backup, version: self.originalVersion, team: self.plan.team, unsignedSource: self.plan.unsignedSource)
                    // A failed target may contain invalid executables. Use only
                    // the verified original controller to release the backend.
                    let control = backup.appendingPathComponent("Contents/Resources/cage")
                    let handoffData = try CageUpdateFiles.run(control.path, ["prepare-update", "--json"], timeout: 90)
                    guard let handoff = try JSONSerialization.jsonObject(with: handoffData) as? [String: Any], handoff["status"] as? String == "prepared" else {
                        throw CageUpdateError("Бэкенд новой версии ещё не завершил работу. Резервная копия прежней версии сохранена.")
                    }
                    if !originalIntact { try self.restoreOriginal() }
                    try CageUpdateFiles.verifyInstalledOriginal(target, version: self.originalVersion, team: self.plan.team, unsignedSource: self.plan.unsignedSource)
                    message += ". Прежняя версия восстановлена. Повторите попытку позже."
                } else { message += ". Прежняя версия сохранена." }
                canOpen = true
            } catch { message += ". Автоматическое восстановление не завершилось. Непроверенное приложение не было запущено. Резервная копия: \(backup.path)." }
            self.record(success: false, message: message)
            DispatchQueue.main.async {
                guard canOpen else {
                    let alert = NSAlert(); alert.messageText = "Не удалось завершить обновление и восстановление Cage"; alert.informativeText = message; alert.runModal()
                    self.exitHelper(); return
                }
                self.installLocks.removeAll()
                let configuration = NSWorkspace.OpenConfiguration(); configuration.activates = true; configuration.createsNewApplicationInstance = true; configuration.environment = CageProfile.relaunchEnvironment()
                NSWorkspace.shared.openApplication(at: URL(fileURLWithPath: self.plan.target), configuration: configuration) { app, _ in
                    if app == nil {
                        let alert = NSAlert(); alert.messageText = "Не удалось завершить обновление Cage"; alert.informativeText = message; alert.runModal()
                    }
                    self.exitHelper()
                }
            }
        }
    }
    private func record(success: Bool, message: String) {
        guard let data = try? JSONSerialization.data(withJSONObject: ["success": success, "message": message, "version": plan.version]) else { return }
        try? CageUpdateFiles.write(data, to: URL(fileURLWithPath: plan.resultPath))
    }
    private func cleanSuccessfulTask() {
        discardCLIArchive()
        let directory = URL(fileURLWithPath: plan.backup).deletingLastPathComponent()
        try? FileManager.default.removeItem(at: directory)
    }
    private func finishBeforeCommit(_ message: String) { send(["status": "error", "message": message]); exitHelper() }
    private func send(_ value: [String: Any]) {
        if var data = try? JSONSerialization.data(withJSONObject: value) { data.append(10); try? FileHandle.standardOutput.write(contentsOf: data) }
    }
    private func exitHelper() { DispatchQueue.main.async { NSApp.terminate(nil) } }
}
