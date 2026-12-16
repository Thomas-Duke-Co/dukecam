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
        }
    }
}

/// Minimal settings: worker identity + pending-upload status.
///
/// There is intentionally *no* connection setup here. The backend
/// (dukecam.thomasduke.io) is reachable without a token, so a fresh install
/// captures right away — the only field a field worker ever needs is their name
/// (for photo attribution). The base-URL override lives under "Advanced" purely
/// for on-LAN dev testing and is never needed by testers.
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
                    Button("Retry now") { Task { await appState.uploads.resume() } }
                }
                Section {
                    DisclosureGroup("Advanced") {
                        TextField("Server URL (blank = default)", text: $baseURL)
                            .textInputAutocapitalization(.never).autocorrectionDisabled().keyboardType(.URL)
                        Button(savedAdvanced ? "Saved ✓" : "Save") { saveAdvanced() }
                    }
                } footer: {
                    Text("For office-LAN dev testing only, point at http://192.168.100.243:4010. Leave blank otherwise — the default (\(AppConfig.baseURL)) needs no setup.")
                }
                Section("About") {
                    LabeledContent("Version", value: Bundle.main.shortVersion)
                }
            }
            .navigationTitle("Settings")
            .onAppear { load() }
        }
    }

    private func load() {
        name = appState.workerName
        baseURL = UserDefaults.standard.string(forKey: Auth.baseOverrideKey) ?? ""
    }

    private func saveAdvanced() {
        UserDefaults.standard.set(baseURL.trimmingCharacters(in: .whitespaces), forKey: Auth.baseOverrideKey)
        savedAdvanced = true
    }
}

extension Bundle {
    var shortVersion: String {
        (infoDictionary?["CFBundleShortVersionString"] as? String) ?? "1.0"
    }
}
