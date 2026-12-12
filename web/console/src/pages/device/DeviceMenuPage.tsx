import { DeviceMenu } from '../../DeviceShell';
import { useMe } from '../../me';
import { useSetChatContext } from '../../chatContext';

// The Menu tile's page on a taproom device: happy hour, printing, gluten
// reduced and decorations, as far as this device may do them.
export default function DeviceMenuPage() {
  useSetChatContext('the menu jobs on a taproom device');
  const me = useMe();
  if (!me) return null;
  return <DeviceMenu me={me} />;
}
