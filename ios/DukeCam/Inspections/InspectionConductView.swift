import SwiftUI

/// Conduct a walk: per-suite photo groups, each fed by burst camera or a roll
/// import. Everything is stored offline; "Sync" pushes it to the server.
struct InspectionConductView: View {
    let draftID: UUID
    @EnvironmentObject private var appState: AppState
    @ObservedObject private var store = InspectionStore.shared
    @StateObject private var propStore = PropertyStore()

    @State private var showGroupPicker = false
    @State private var captureGroup: UUID?      // group currently shooting into
    @State private var showCamera = false
    @State private var showRoll = false
    @State private var confirmDiscard = false

    private var draft: InspectionDraft? { store.drafts.first(where: { $0.id == draftID }) }

    var body: some View {
        List {
            if let draft {
                statusSection(draft)
                ForEach(draft.groups) { group in groupSection(group) }
            }
            addGroupButton
        }
        .navigationTitle(draft?.propertyName ?? "Inspection")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) {
                Button { Task { await store.sync(draftID, manual: true) } } label: {
                    if store.isSyncing(draftID) { ProgressView() }
                    else { Label("Sync", systemImage: "arrow.triangle.2.circlepath") }
                }
                .disabled((draft?.synced ?? true) || store.isSyncing(draftID))
            }
        }
        .task { await loadUnits() }
        .sheet(isPresented: $showGroupPicker) { groupPicker }
        .sheet(isPresented: $showRoll) {
            if let g = captureGroup {
                PhotoPicker(sink: sink(for: g)) { _, errors in
                    if !errors.isEmpty {
                        appState.report("\(errors.count) photo\(errors.count == 1 ? "" : "s") couldn't be added: \(errors.first ?? "")")
                    }
                }
                .ignoresSafeArea()
            }
        }
        .fullScreenCover(isPresented: $showCamera) {
            if let g = captureGroup { BurstCameraView(sink: sink(for: g)) }
        }
        .confirmationDialog("Discard the photos the server rejected?", isPresented: $confirmDiscard, titleVisibility: .visible) {
            Button("Discard", role: .destructive) { store.discardFailed(draftID) }
        }
    }

    // MARK: Sections

    @ViewBuilder
    private func statusSection(_ draft: InspectionDraft) -> some View {
        if draft.syncError != nil || draft.failedCount > 0 {
            Section {
                if let err = draft.syncError {
                    Label(err, systemImage: "exclamationmark.icloud").font(.footnote).foregroundStyle(.orange)
                }
                if draft.failedCount > 0 {
                    Text("\(draft.failedCount) photo\(draft.failedCount == 1 ? " was" : "s were") rejected by the server.")
                        .font(.footnote).foregroundStyle(.red)
                    HStack {
                        Button("Retry") { store.retryFailed(draftID) }.buttonStyle(.bordered).tint(Theme.teal)
                        Button("Discard", role: .destructive) { confirmDiscard = true }.buttonStyle(.bordered)
                    }
                    .controlSize(.small)
                }
            }
        }
    }

    private func groupSection(_ group: InspectionGroup) -> some View {
        Section {
            HStack {
                Label("\(group.photos.count) photo\(group.photos.count == 1 ? "" : "s")",
                      systemImage: "photo.stack").font(.subheadline)
                Spacer()
                if group.failedCount > 0 {
                    Label("\(group.failedCount) failed", systemImage: "exclamationmark.triangle.fill")
                        .font(.caption).foregroundStyle(.red)
                } else if group.synced {
                    Image(systemName: "checkmark.icloud").foregroundStyle(.green)
                }
            }
            HStack(spacing: 10) {
                Button { startCapture(group.id, camera: true) } label: {
                    Label("Take Photos", systemImage: "camera.fill").frame(maxWidth: .infinity)
                }
                .buttonStyle(.borderedProminent).tint(Theme.teal).controlSize(.small)
                Button { startCapture(group.id, camera: false) } label: {
                    Label("Add from Roll", systemImage: "photo.on.rectangle.angled").frame(maxWidth: .infinity)
                }
                .buttonStyle(.bordered).tint(Theme.teal).controlSize(.small)
            }
        } header: {
            Text(group.label)
        }
    }

    /// Always enabled: "Whole property" doesn't need the suite list.
    private var addGroupButton: some View {
        Button { showGroupPicker = true } label: {
            Label("Add suite group", systemImage: "plus.rectangle.on.rectangle")
        }
    }

    // MARK: Suite group picker

    private var groupPicker: some View {
        NavigationStack {
            List {
                Button("Whole property") { store.addGroup(to: draftID, label: "Walk-through Photos", unitID: nil); showGroupPicker = false }
                ForEach(propStore.units) { u in
                    Button(u.label) {
                        store.addGroup(to: draftID, label: u.suite, unitID: u.unitID)
                        showGroupPicker = false
                    }
                }
                if propStore.units.isEmpty {
                    Text(propStore.loadingUnits ? "Loading suites…" : "No suite list available offline.")
                        .font(.footnote).foregroundStyle(.secondary)
                }
            }
            .navigationTitle("Add group")
            .navigationBarTitleDisplayMode(.inline)
        }
    }

    // MARK: Actions

    private func startCapture(_ groupID: UUID, camera: Bool) {
        captureGroup = groupID
        if camera { showCamera = true } else { showRoll = true }
    }

    private func sink(for groupID: UUID) -> PhotoSink {
        let store = self.store
        let draftID = self.draftID
        return PhotoSink { photo in try await store.save(photo, to: draftID, group: groupID) }
    }

    private func loadUnits() async {
        guard let draft, propStore.units.isEmpty else { return }
        let p = Property(id: draft.propertyID, name: draft.propertyName, city: "", address: "", prospect: false)
        await propStore.loadUnits(for: p)
    }
}
