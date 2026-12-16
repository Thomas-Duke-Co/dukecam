import SwiftUI

/// Primary field screen: pick a property + suite, then shoot a burst or import a
/// batch from the roll. Every photo is stamped with building/unit/scope and
/// written straight into the offline UploadQueue.
struct CaptureView: View {
    @EnvironmentObject private var appState: AppState
    @StateObject private var store = PropertyStore()

    @State private var property: Property?
    @State private var unit: Unit?
    @State private var caption = ""
    @State private var tag = "progress"

    @State private var showCamera = false
    @State private var showRoll = false

    private var scope: PhotoScope { unit == nil ? .property : .tenant }

    var body: some View {
        NavigationStack {
            Form {
                propertySection
                detailsSection
                captureSection
                statusSection
            }
            .navigationTitle("Capture")
            .task { await store.loadProperties() }
            .refreshable { await store.loadProperties() }
            .sheet(isPresented: $showRoll) {
                PhotoPicker(sink: makeSink()) { _, errors in
                    if !errors.isEmpty {
                        appState.report("\(errors.count) photo\(errors.count == 1 ? "" : "s") couldn't be added: \(errors.first ?? "")")
                    }
                }
                .ignoresSafeArea()
            }
            .fullScreenCover(isPresented: $showCamera) {
                BurstCameraView(sink: makeSink())
            }
        }
    }

    // MARK: Sections

    private var propertySection: some View {
        Section("Property & suite") {
            if store.loadingProperties && store.properties.isEmpty {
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
                if store.loadingUnits && store.units.isEmpty { ProgressView() }
            }
            if let err = store.error { Text(err).font(.footnote).foregroundStyle(store.properties.isEmpty ? .red : .secondary) }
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
            if let property {
                Text("Tagging to \(property.name)\(unit.map { " · \($0.suite)" } ?? " · whole property").")
            } else {
                Text("Pick a property to start.")
            }
        }
    }

    @ViewBuilder
    private var statusSection: some View {
        if appState.pendingUploads > 0 || !appState.failedUploads.isEmpty {
            Section {
                if appState.pendingUploads > 0 {
                    Label("\(appState.pendingUploads) photo\(appState.pendingUploads == 1 ? "" : "s") waiting to upload",
                          systemImage: "arrow.up.circle")
                        .foregroundStyle(Theme.teal)
                }
                if !appState.failedUploads.isEmpty {
                    Label("\(appState.failedUploads.count) failed — see Settings to retry or discard",
                          systemImage: "exclamationmark.triangle.fill")
                        .foregroundStyle(.red)
                }
            }
        }
    }

    // MARK: Actions

    /// A sink that writes one photo into the upload queue with the
    /// tags selected right now. Errors are thrown back to the camera overlay or
    /// the picker's summary alert.
    private func makeSink() -> PhotoSink {
        let meta = UploadMetadata(
            projectID: 0,               // building-first: server resolves the project from building_id
            workerName: appState.workerName,
            caption: caption,
            tag: tag,
            buildingID: property?.id,
            unitID: unit?.unitID,
            scope: scope.rawValue
        )
        let uploads = appState.uploads
        return PhotoSink { photo in try await uploads.enqueue(photo, metadata: meta) }
    }
}
