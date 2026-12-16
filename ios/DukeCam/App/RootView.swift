import SwiftUI

/// Tab shell: Capture (the primary field action), Inspections, and Settings.
struct RootView: View {
    @EnvironmentObject private var appState: AppState

    var body: some View {
        TabView {
            CaptureView()
                .tabItem { Label("Capture", systemImage: "camera.fill") }

            InspectionsView()
                .tabItem { Label("Inspections", systemImage: "checklist") }

            SettingsView()
                .tabItem { Label("Settings", systemImage: "gearshape.fill") }
                .badge(appState.failedUploads.count)
        }
        .alert("DukeCam", isPresented: Binding(
            get: { appState.alertMessage != nil },
            set: { if !$0 { appState.alertMessage = nil } }
        )) {
            Button("OK", role: .cancel) { appState.alertMessage = nil }
        } message: {
            Text(appState.alertMessage ?? "")
        }
    }
}

/// Settings: worker identity, upload status (pending + failed list), and the
/// base-URL override for self-hosted or LAN servers.
///
/// There is intentionally no connection setup here: the default server is
/// reachable without a token, so a fresh install captures right away.
struct SettingsView: View {
    @EnvironmentObject private var appState: AppState
    @State private var name: String = ""
    @State private var baseURL: String = ""
    @State private var savedName = false
    @State private var savedAdvanced = false

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    TextField("Your name", text: $name)
                        .textInputAutocapitalization(.words)
                    Button(savedName ? "Saved ✓" : "Save") {
                        appState.setWorker(name); savedName = true
                    }
                    .disabled(name.trimmingCharacters(in: .whitespaces).isEmpty)
                } header: {
                    Text("Who are you?")
                } footer: {
                    Text("Tags your photos so the office knows who shot them. That's the only setup — capture works right away.")
                }
                Section("Uploads") {
                    HStack {
                        Text("Pending")
                        Spacer()
                        Text("\(appState.pendingUploads)")
                            .foregroundStyle(appState.pendingUploads > 0 ? Theme.teal : .secondary)
                    }
                    Button("Retry now") { appState.retryAll() }
                }
                if !appState.failedUploads.isEmpty { failedSection }
                Section {
                    DisclosureGroup("Advanced") {
                        TextField("Server URL (blank = default)", text: $baseURL)
                            .textInputAutocapitalization(.never).autocorrectionDisabled().keyboardType(.URL)
                        Button(savedAdvanced ? "Saved ✓" : "Save") { saveAdvanced() }
                    }
                } footer: {
                    Text("Only for a self-hosted or LAN server, e.g. http://192.168.1.10:4010. Leave blank to use the default (\(AppConfig.baseURL)).")
                }
                Section("About") {
                    LabeledContent("Version", value: Bundle.main.shortVersion)
                }
            }
            .navigationTitle("Settings")
            .onAppear { load() }
        }
    }

    private var failedSection: some View {
        Section {
            ForEach(appState.failedUploads) { row in
                VStack(alignment: .leading, spacing: 6) {
                    Text(row.caption.isEmpty ? "Photo from \(row.createdAt.formatted(date: .abbreviated, time: .shortened))" : row.caption)
                        .font(.subheadline)
                    Text(row.lastError ?? "Rejected by the server")
                        .font(.caption).foregroundStyle(.red)
                    HStack {
                        Button("Retry") { appState.retry(row.id) }
                            .buttonStyle(.bordered).tint(Theme.teal)
                        Button("Discard", role: .destructive) { appState.discard(row.id) }
                            .buttonStyle(.bordered)
                    }
                    .controlSize(.small)
                }
                .padding(.vertical, 2)
            }
        } header: {
            Text("Failed uploads (\(appState.failedUploads.count))")
        } footer: {
            Text("The server rejected these photos. They stay on this phone until you retry or discard them.")
        }
    }

    private func load() {
        name = appState.workerName
        baseURL = UserDefaults.standard.string(forKey: Auth.baseOverrideKey) ?? ""
    }

    private func saveAdvanced() {
        UserDefaults.standard.set(baseURL.trimmingCharacters(in: .whitespaces), forKey: Auth.baseOverrideKey)
        savedAdvanced = true
        appState.retryAll()
    }
}

extension Bundle {
    var shortVersion: String {
        (infoDictionary?["CFBundleShortVersionString"] as? String) ?? "1.0"
    }
}
