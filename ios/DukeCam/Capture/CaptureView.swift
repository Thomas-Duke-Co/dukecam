import SwiftUI

/// Primary field screen: pick a property + suite, then shoot a burst or import a
/// batch from the roll. Every photo is stamped with building/unit/scope and
/// dropped into the offline UploadQueue.
struct CaptureView: View {
    @EnvironmentObject private var appState: AppState
    @StateObject private var store = PropertyStore()

    @State private var property: Property?
    @State private var unit: Unit?
    @State private var caption = ""
    @State private var tag = "progress"

    @State private var showCamera = false
    @State private var showRoll = false
    @State private var justQueued = 0

    private var scope: PhotoScope { unit == nil ? .property : .tenant }

    var body: some View {
        NavigationStack {
            Form {
                propertySection
                detailsSection
                captureSection
                if justQueued > 0 { queuedBanner }
            }
            .navigationTitle("Capture")
            .task { if store.properties.isEmpty { await store.loadProperties() } }
            .sheet(isPresented: $showRoll) {
                PhotoPicker { images in queue(images) }.ignoresSafeArea()
            }
            .fullScreenCover(isPresented: $showCamera) {
                BurstCameraView { image in queue([image]) }
            }
        }
    }

    // MARK: Sections

    private var propertySection: some View {
        Section("Property & suite") {
            if store.loadingProperties {
                HStack { ProgressView(); Text("Loading properties…").foregroundStyle(.secondary) }
            }
            Picker("Property", selection: $property) {
                Text("— Select —").tag(Property?.none)
                ForEach(store.properties) { p in
                    Text((p.prospect ? "⟡ " : "") + p.name).tag(Property?.some(p))
                }
            }
            .onChange(of: property) { _, newValue in
                unit = nil
                Task { await store.loadUnits(for: newValue) }
            }

            if property != nil {
                Picker("Suite", selection: $unit) {
                    Text("— Whole property —").tag(Unit?.none)
                    ForEach(store.units) { u in Text(u.label).tag(Unit?.some(u)) }
                }
                if store.loadingUnits { ProgressView() }
            }
            if let err = store.error { Text(err).font(.footnote).foregroundStyle(.red) }
        }
    }

    private var detailsSection: some View {
        Section("Details") {
            TextField("Caption (optional)", text: $caption, axis: .vertical)
            Picker("Type", selection: $tag) {
                ForEach(AppConfig.photoTags, id: \.self) { Text($0.capitalized).tag($0) }
            }
            .pickerStyle(.segmented)
        }
    }

    private var captureSection: some View {
        Section {
            Button { showCamera = true } label: {
                Label("Take Photos", systemImage: "camera.fill").frame(maxWidth: .infinity)
            }
            .buttonStyle(.borderedProminent).tint(Theme.teal)
            .disabled(property == nil)

            Button { showRoll = true } label: {
                Label("Add from Roll", systemImage: "photo.on.rectangle.angled").frame(maxWidth: .infinity)
            }
            .buttonStyle(.bordered).tint(Theme.teal)
            .disabled(property == nil)
        } footer: {
            Text(property == nil
                 ? "Pick a property to start."
                 : "Tagging to \(property!.name)\(unit.map { " · \($0.suite)" } ?? " · whole property").")
        }
    }

    private var queuedBanner: some View {
        Section {
            Label("\(justQueued) photo\(justQueued == 1 ? "" : "s") queued for upload",
                  systemImage: "checkmark.circle.fill")
                .foregroundStyle(Theme.teal)
        }
    }

    // MARK: Actions

    private func queue(_ images: [UIImage]) {
        guard let property, !images.isEmpty else { return }
        let worker = appState.workerName
        for img in images {
            Task {
                await appState.uploads.enqueue(
                    image: img,
                    projectID: 0,               // building-first: server resolves the project from building_id
                    workerName: worker,
                    caption: caption,
                    tag: tag,
                    buildingID: property.id,
                    unitID: unit?.unitID,
                    scope: scope.rawValue
                )
                await appState.refreshPending()
            }
        }
        justQueued += images.count
    }
}
