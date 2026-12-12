import { Link } from 'react-router-dom';
import MenuDecor from '../MenuDecor';
import { useSetChatContext } from '../../chatContext';

// The decoration switch on a taproom device: the Menu page's panel, alone,
// with the choices sized for a thumb. Each pick saves itself.
export default function DeviceDecor() {
  useSetChatContext('the menu board decoration switch on a taproom device');
  return (
    <div className="page device-checklist">
      <div className="page-head">
        <nav className="crumbs">
          <Link to="/">Home</Link>
          <span className="crumb-sep">/</span>
          <Link to="/device/menu">Menu</Link>
          <span className="crumb-sep">/</span>
          <span>Decorations</span>
        </nav>
      </div>
      <MenuDecor />
    </div>
  );
}
