import SwiftUI

/// Conduct a walk: per-suite photo groups, each fed by burst camera or a roll
/// import. Everything is stored offline; "Sync" pushes it to the server.
struct InspectionConductView: View {
    let draftID: UUID
    @ObservedObject private var store = InspectionStore.shared

    @State private var units: [Unit] = []
    @State private var showGroupPicker = false
    @State private var captureGroup: UUID?      // group currently shooting into
    @State private var showCamera = false
    @State private var showRoll = false

    private var draft: InspectionDraft? { store.drafts.first(where: { $0.id == draftID }) }

    var body: some View {
        List {
            if let draft {
                ForEach(draft.groups) { group in groupSection(draft, group) }
            }
            addGroupButton
        }
        .navigationTitle(draft?.propertyName ?? "Inspection")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) {
                Button { Task { await store.sync(draftID) } } label: {
                    if store.syncing { ProgressView() }
                    else { Label("Sync", systemImage: "arrow.triangle.2.circlepath") }
                }
                .disabled(draft?.synced ?? true)
            }
        }
        .task { await loadUnits() }
        .sheet(isPresented: $showGroupPicker) { groupPicker }
        .sheet(isPresented: $showRoll) {
            PhotoPicker { images in addToActiveGroup(images) }.ignoresSafeArea()
        }
        .fullScreenCover(isPresented: $showCamera) {
            BurstCameraView { image in addToActiveGroup([image]) }
        }
    }

    // MARK: Group section

    private func groupSection(_ draft: InspectionDraft, _ group: InspectionGroup) -> some View {
        Section {
            HStack {
                Label("\(group.photos.count) photo\(group.photos.count == 1 ? "" : "s")",
                      systemImage: "photo.stack").font(.subheadline)
                Spacer()
                if group.synced { Image(systemName: "checkmark.icloud").foregroundStyle(.green) }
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

    private var addGroupButton: some View {
        Button { showGroupPicker = true } label: {
            Label("Add suite group", systemImage: "plus.rectangle.on.rectangle")
        }
        .disabled(units.isEmpty)
    }

    // MARK: Suite group picker

    private var groupPicker: some View {
        NavigationStack {
            List {
                Button("Whole property") { store.addGroup(to: draftID, label: "Walk-through Photos", unitID: nil); showGroupPicker = false }
                ForEach(units) { u in
                    Button(u.label) {
                        store.addGroup(to: draftID, label: u.suite, unitID: u.unitID)
                        showGroupPicker = false
                    }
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

    private func addToActiveGroup(_ images: [UIImage]) {
        guard let g = captureGroup, !images.isEmpty else { return }
        store.addPhotos(images, to: draftID, group: g, caption: "")
    }

    private func loadUnits() async {
        guard let draft, units.isEmpty else { return }
        units = (try? await DukeCamAPI.shared.units(buildingID: draft.propertyID)) ?? []
    }
}
