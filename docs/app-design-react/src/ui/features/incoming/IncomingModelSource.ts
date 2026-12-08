/**
 * A host data hook called by a portable outlet only while its view is mounted.
 * The hook may capture current inputs, but must call the same controller hook
 * for a mounted key. Change the key to reset the controller's state.
 */
export type MountedIncomingModel<Model> = {
  key?: string;
  useModel: () => Model;
};
