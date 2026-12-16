import SwiftUI

@main
struct DukeCamApp: App {
    @StateObject private var appState = AppState()

    var body: some Scene {
        WindowGroup {
            RootView()
                .environmentObject(appState)
                .tint(Theme.teal)
                .task { await appState.bootstrap() }
        }
    }
}
