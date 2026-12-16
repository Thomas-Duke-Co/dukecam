import SwiftUI

@main
struct DukeCamApp: App {
    @StateObject private var appState = AppState()
    @Environment(\.scenePhase) private var scenePhase

    var body: some Scene {
        WindowGroup {
            RootView()
                .environmentObject(appState)
                .tint(Theme.teal)
                .task { await appState.bootstrap() }
        }
        .onChange(of: scenePhase) { _, phase in
            if phase == .active { appState.becameActive() }
        }
    }
}
