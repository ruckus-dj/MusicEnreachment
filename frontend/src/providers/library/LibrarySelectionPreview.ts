import { previewLibraryPublicationSelection } from "../../api/generated/client";
import type { LibrarySelectionData } from "../../ui/features/library/LibrarySelectionWorkspace";

/** Transport authority for previewing exact local positions; no bulk delete. */
export const productionLibrarySelectionData: LibrarySelectionData = {
  async preview(positions, signal) {
    const pairs = positions.map(({ release_id, position_id }) => ({
      release_id,
      position_id,
    }));
    const response = await previewLibraryPublicationSelection(
      { positions: pairs },
      { signal },
    );
    if (response.status !== 200)
      throw new Error("The library selection preview request failed.");
    const rows = response.data.items ?? [];
    if (
      rows.length !== pairs.length ||
      rows.some(
        (row, index) =>
          row.release_id !== pairs[index].release_id ||
          row.position_id !== pairs[index].position_id,
      )
    ) {
      throw new Error(
        "The library selection preview response did not match the selected positions.",
      );
    }
    return { status: "ready", rows };
  },
};
